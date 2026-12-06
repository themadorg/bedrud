package handlers

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"bedrud/config"
	"bedrud/internal/auth"
	"bedrud/internal/database"
	"bedrud/internal/lkutil"
	"bedrud/internal/models"
	"bedrud/internal/queue"
	"bedrud/internal/repository"
	"bedrud/internal/services"
	"bedrud/internal/storage"

	"github.com/gofiber/fiber/v2"
	lkauth "github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"github.com/rs/zerolog/log"
)

const (
	orderAsc  = "asc"
	orderDesc = "desc"
	queryTrue = "true"

	uploadBackendInline = "inline"
	uploadBackendDisk   = "disk"
	uploadBackendS3     = "s3"

	extPNG  = ".png"
	extJPG  = ".jpg"
	extGIF  = ".gif"
	extWebP = ".webp"

	schemeHTTP  = "http"
	schemeHTTPS = "https"
	schemeWS    = "ws"
	schemeWSS   = "wss"

	settingFrontendURL       = "frontendUrl"
	settingLiveKitHost       = "livekitHost"
	settingGoogleRedirectURL = "googleRedirectUrl"

	healthStatusError    = "error"
	healthStatusDegraded = "degraded"
)

// livekitTokenTTL is the validity duration for LiveKit access tokens.
// LK server auto-refreshes tokens for connected clients (10-min TTL),
// so this TTL primarily controls:
//
//	(a) initial connection gating,
//	(b) reconnection window after network interruption when auto-refresh is unavailable,
//	(c) self-hosted token revocation window (kicked users can't rejoin after TTL).
const livekitTokenTTL = 2 * time.Hour

func boolPtr(b bool) *bool { return &b }

// roomDeleteDedupeKey keys a room_delete job by what it will actually do, not
// merely by which room it targets. An archive and a purge are different
// operations sharing one job type; keying on the room alone would let a queued
// archive absorb an admin's purge, so recordings would survive a wipe the admin
// explicitly ordered and the request would still report success.
//
// Both orderings still reach the purge: run first, it hard-deletes the room and
// the archive job then no-ops on a missing row; run second, GetRoom does not
// filter deleted_at, so it still finds the archived room and wipes it.
func roomDeleteDedupeKey(roomID string, purge bool) string {
	if purge {
		return roomID + ":purge"
	}
	return roomID
}

type RoomHandler struct {
	roomRepo      *repository.RoomRepository
	userRepo      *repository.UserRepository
	recordingRepo *repository.RecordingRepository
	webhookRepo   *repository.WebhookRepository
	livekitHost   string
	apiKey        string
	apiSecret     string
	client        livekit.RoomService
	uploadStore   storage.ChatUploadStore
	uploadMax     int64
	uploadTracker *storage.ChatUploadTracker
	cleanupSvc    *services.RoomCleanupService
	settingsRepo  *repository.SettingsRepository
	// guestIDSecret signs stable guest identity cookies (session secret).
	guestIDSecret string
	secureCookies bool
}

func (h *RoomHandler) participantDisplayName(claims *auth.Claims) string {
	if claims == nil {
		return ""
	}
	fallback := strings.TrimSpace(claims.Name)
	if claims.UserID == "" {
		return fallback
	}
	if h.userRepo == nil {
		return fallback
	}
	u, err := h.userRepo.GetUserByID(claims.UserID)
	if err != nil || u == nil {
		return fallback
	}
	if name := strings.TrimSpace(u.Name); name != "" {
		return name
	}
	return fallback
}

// resolveLiveKitHost returns the browser LiveKit signaling URL.
// Remote debug: always the server URL (e.g. wss://dev.example.com/livekit) — never
// localhost or a Vite proxy. HTTPS page origins upgrade ws:// → wss:// only.
func resolveLiveKitHost(c *fiber.Ctx, host string) string {
	if host == "" {
		return host
	}

	origin := strings.TrimSpace(c.Get("Origin"))
	if origin == "" {
		if ref := strings.TrimSpace(c.Get("Referer")); ref != "" {
			if u, err := url.Parse(ref); err == nil {
				origin = u.Scheme + "://" + u.Host
			}
		}
	}
	if origin == "" {
		return host
	}

	ou, err := url.Parse(origin)
	if err != nil {
		return host
	}

	if ou.Scheme == schemeHTTPS {
		if strings.HasPrefix(host, "ws://") {
			return "wss://" + strings.TrimPrefix(host, "ws://")
		}
		if strings.HasPrefix(host, "http://") {
			return "https://" + strings.TrimPrefix(host, "http://")
		}
	}

	return host
}

func (h *RoomHandler) clientLiveKitHost(c *fiber.Ctx) string {
	return resolveLiveKitHost(c, h.livekitHost)
}

type AdminUpdateRoomSettingsInput struct {
	AllowChat          *bool `json:"allowChat"`
	AllowVideo         *bool `json:"allowVideo"`
	AllowAudio         *bool `json:"allowAudio"`
	RequireApproval    *bool `json:"requireApproval"`
	E2EE               *bool `json:"e2ee"`
	IsPersistent       *bool `json:"isPersistent"`
	AllowWelcomeSounds *bool `json:"allowWelcomeSounds"`
}

type CreateRoomRequest struct {
	Name            string `json:"name"`
	MaxParticipants int    `json:"maxParticipants"`
	// IsPublic is a pointer so that an omitted field stays distinguishable from an
	// explicit false: rooms default to public, and only an explicit false makes one private.
	IsPublic *bool               `json:"isPublic"`
	Mode     string              `json:"mode"`
	Settings models.RoomSettings `json:"settings"`
}

type JoinRoomRequest struct {
	RoomName string `json:"roomName"`
}

func NewRoomHandler(
	client livekit.RoomService,
	lkCfg *config.LiveKitConfig,
	chatCfg *config.ChatConfig,
	roomRepo *repository.RoomRepository,
	userRepo *repository.UserRepository,
	recordingRepo *repository.RecordingRepository,
	settingsRepo *repository.SettingsRepository,
	webhookRepo *repository.WebhookRepository,
	uploadTracker *storage.ChatUploadTracker,
	cleanupSvc *services.RoomCleanupService,
) *RoomHandler {
	return NewRoomHandlerWithSecrets(client, lkCfg, chatCfg, roomRepo, userRepo, recordingRepo, settingsRepo, webhookRepo, uploadTracker, cleanupSvc, "", false)
}

// NewRoomHandlerWithSecrets is like NewRoomHandler but sets guest identity cookie signing.
func NewRoomHandlerWithSecrets(
	client livekit.RoomService,
	lkCfg *config.LiveKitConfig,
	chatCfg *config.ChatConfig,
	roomRepo *repository.RoomRepository,
	userRepo *repository.UserRepository,
	recordingRepo *repository.RecordingRepository,
	settingsRepo *repository.SettingsRepository,
	webhookRepo *repository.WebhookRepository,
	uploadTracker *storage.ChatUploadTracker,
	cleanupSvc *services.RoomCleanupService,
	guestIDSecret string,
	secureCookies bool,
) *RoomHandler {
	uploadMax := chatCfg.Uploads.MaxBytes.Int64()
	if uploadMax == 0 {
		uploadMax = 10 * 1024 * 1024
	}

	return &RoomHandler{
		roomRepo:      roomRepo,
		userRepo:      userRepo,
		webhookRepo:   webhookRepo,
		livekitHost:   lkCfg.Host,
		apiKey:        lkCfg.APIKey,
		apiSecret:     lkCfg.APISecret,
		recordingRepo: recordingRepo,
		client:        client,
		uploadStore:   storage.NewChatUploadStore(&chatCfg.Uploads),
		uploadMax:     uploadMax,
		uploadTracker: uploadTracker,
		cleanupSvc:    cleanupSvc,
		settingsRepo:  settingsRepo,
		guestIDSecret: guestIDSecret,
		secureCookies: secureCookies,
	}
}

// welcomeSoundsEnabled reports the admin switch; without settings the feature stays off.
func (h *RoomHandler) welcomeSoundsEnabled() bool {
	if h.settingsRepo == nil {
		return false
	}
	s, err := h.settingsRepo.GetEffectiveSettings()
	return err == nil && s.WelcomeSoundEnabled
}

func (h *RoomHandler) maxParticipantsLimit() int {
	if h.settingsRepo == nil {
		return 1000
	}
	s, err := h.settingsRepo.GetEffectiveSettings()
	if err != nil || s.MaxParticipantsLimit <= 0 {
		return 1000
	}
	return s.MaxParticipantsLimit
}

const defaultChatUploadMaxBytes int64 = 10 * 1024 * 1024
const defaultChatUploadMaxDimension = 8192

// effectiveChatUploadMaxBytes: settings (>0) → handler boot config → default 10 MiB.
func effectiveChatUploadMaxBytes(s *models.SystemSettings, bootMax int64) int64 {
	if s != nil && s.ChatUploadMaxBytes > 0 {
		return s.ChatUploadMaxBytes
	}
	if bootMax > 0 {
		return bootMax
	}
	return defaultChatUploadMaxBytes
}

// effectiveChatUploadMaxDimension: settings (>0) → default 8192.
func effectiveChatUploadMaxDimension(s *models.SystemSettings) int {
	if s != nil && s.ChatUploadMaxDimension > 0 {
		return s.ChatUploadMaxDimension
	}
	return defaultChatUploadMaxDimension
}

func (h *RoomHandler) withAuth(ctx context.Context, grants ...*lkauth.VideoGrant) context.Context {
	ctx, err := lkutil.AuthContext(ctx, h.apiKey, h.apiSecret, grants...)
	if err != nil {
		log.Error().Err(err).Msg("Failed to create LK auth context")
	}
	return ctx
}

// CreateRoom creates a new meeting room.
// POST /api/room/create
//
// @Summary Create room
// @Description Create a new meeting room with optional settings.
// @Tags rooms
// @Accept json
// @Produce json
// @Param request body CreateRoomRequest true "Room creation parameters"
// @Success 201 {object} map[string]interface{} "{id, name, token, ...}"
// @Failure 400 {object} ErrorResponse "Invalid request"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 403 {object} ErrorResponse "Email not verified"
// @Failure 500 {object} ErrorResponse "Failed to create room"
// @Router /room/create [post]
func (h *RoomHandler) CreateRoom(c *fiber.Ctx) error {
	var req CreateRoomRequest
	if err := c.BodyParser(&req); err != nil {
		return c.Status(400).JSON(fiber.Map{"error": "Invalid request body"})
	}

	// Default room settings: recordings enabled, other settings from request or zero
	req.Settings.RecordingsAllowed = true

	// Rooms are public unless the caller asks for a private one.
	isPublic := true
	if req.IsPublic != nil {
		isPublic = *req.IsPublic
	}

	// Normalize: trim whitespace, lowercase
	req.Name = strings.TrimSpace(strings.ToLower(req.Name))

	// Auto-generate name if not provided
	if req.Name == "" {
		generated, err := models.GenerateRandomRoomName()
		if err != nil {
			log.Error().Err(err).Msg("Failed to generate random room name")
			return c.Status(500).JSON(fiber.Map{"error": "Failed to generate room name"})
		}
		req.Name = generated
	}

	// Validate the room name (URL-safe check)
	if err := models.ValidateRoomName(req.Name); err != nil {
		return c.Status(400).JSON(fiber.Map{"error": err.Error()})
	}

	// Validate MaxParticipants
	if req.MaxParticipants < 0 {
		req.MaxParticipants = 0
	}
	limit := h.maxParticipantsLimit()
	if req.MaxParticipants > limit {
		return c.Status(400).JSON(fiber.Map{"error": fmt.Sprintf("maxParticipants must be at most %d", limit)})
	}

	// Validate mode
	validModes := map[string]bool{"standard": true, "webinar": true, "broadcast": true}
	if req.Mode == "" {
		req.Mode = "standard"
	} else if !validModes[req.Mode] {
		return c.Status(400).JSON(fiber.Map{"error": "Invalid room mode"})
	}

	claims := c.Locals("user").(*auth.Claims)
	if claims.Provider == "guest" {
		return c.Status(403).JSON(fiber.Map{"error": "Guests cannot create or manage rooms"})
	}
	isSuperAdmin := false
	for _, a := range claims.Accesses {
		if a == string(models.AccessSuperAdmin) {
			isSuperAdmin = true
			break
		}
	}
	if !isSuperAdmin {
		req.Settings.IsPersistent = false

		// Enforce per-user room creation limit
		settings, err := h.settingsRepo.GetEffectiveSettings()
		if err != nil {
			log.Error().Err(err).Msg("Failed to get settings for room limit check")
			return c.Status(500).JSON(fiber.Map{"error": "Failed to verify room limit"})
		}
		if settings.MaxRoomsPerUser > 0 {
			activeCount, err := h.roomRepo.CountActiveRoomsByUser(claims.UserID)
			if err != nil {
				log.Error().Err(err).Msg("Failed to count user rooms")
				return c.Status(500).JSON(fiber.Map{"error": "Failed to verify room limit"})
			}
			if activeCount >= int64(settings.MaxRoomsPerUser) {
				return c.Status(403).JSON(fiber.Map{
					"error": fmt.Sprintf("Room limit reached (max %d active rooms)", settings.MaxRoomsPerUser),
				})
			}
		}
	}
	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomCreate: true})
	_, err := h.client.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: req.Name, MaxParticipants: uint32(req.MaxParticipants)})
	if err != nil {
		log.Error().Err(err).Str("room", req.Name).Msg("LiveKit CreateRoom failed")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to create media room"})
	}
	room, err := h.roomRepo.CreateRoom(claims.UserID, req.Name, isPublic, req.Mode, req.MaxParticipants, &req.Settings)
	if err != nil {
		// Clean up orphaned LiveKit room on DB failure
		if _, delErr := h.client.DeleteRoom(ctx, &livekit.DeleteRoomRequest{Room: req.Name}); delErr != nil {
			log.Warn().Err(delErr).Str("room", req.Name).Msg("Failed to clean up orphaned LK room")
		}
		// Map specific errors to appropriate HTTP status codes
		if errors.Is(err, models.ErrRoomNameTaken) {
			return c.Status(409).JSON(fiber.Map{"error": err.Error()})
		}
		if errors.Is(err, models.ErrRoomNameInvalid) || errors.Is(err, models.ErrRoomNameTooShort) || errors.Is(err, models.ErrRoomNameTooLong) {
			return c.Status(400).JSON(fiber.Map{"error": err.Error()})
		}
		log.Error().Err(err).Msg("Database CreateRoom failed")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to create room"})
	}

	// Dispatch webhook: room.created
	h.dispatchRoomEvent(c.Context(), models.EventRoomCreated, room.ID, room.Name, claims.UserID)

	return c.JSON(fiber.Map{
		"id": room.ID, "name": room.Name, "createdBy": room.CreatedBy, "isActive": room.IsActive,
		"isPublic": room.IsPublic, "maxParticipants": room.MaxParticipants, "settings": room.Settings,
		settingLiveKitHost: h.clientLiveKitHost(c), "mode": room.Mode,
	})
}

// ensureLiveKitRoom creates the room on LiveKit before a join token is issued.
// A LiveKit with room.auto_create: false, or one that restarted and forgot its
// rooms, otherwise rejects the join. CreateRoom is idempotent on LiveKit.
func (h *RoomHandler) ensureLiveKitRoom(ctx context.Context, room *models.Room) error {
	ctx = h.withAuth(ctx, &lkauth.VideoGrant{RoomCreate: true})
	_, err := h.client.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: room.Name, MaxParticipants: uint32(room.MaxParticipants)})
	return err
}

// JoinRoom allows an authenticated user to join an existing room.
// POST /api/room/join
//
// @Summary Join room
// @Description Join an existing room as an authenticated user.
// @Tags rooms
// @Accept json
// @Produce json
// @Param request body JoinRoomRequest true "Room name"
// @Success 200 {object} map[string]interface{} "{id, name, token, adminId, livekitHost}"
// @Failure 400 {object} ErrorResponse "Invalid request"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 403 {object} ErrorResponse "Email not verified"
// @Failure 404 {object} ErrorResponse "Room not found"
// @Failure 500 {object} ErrorResponse "Failed to join room"
// @Router /room/join [post]
func (h *RoomHandler) JoinRoom(c *fiber.Ctx) error {
	var req JoinRoomRequest
	if err := c.BodyParser(&req); err != nil {
		return c.Status(400).JSON(fiber.Map{"error": "Invalid body"})
	}
	req.RoomName = strings.ToLower(strings.TrimSpace(req.RoomName))
	claims := c.Locals("user").(*auth.Claims)
	room, err := h.roomRepo.GetRoomByName(req.RoomName)
	if err != nil {
		log.Error().Err(err).Str("room", req.RoomName).Msg("Failed to look up room")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to look up room"})
	}
	if room == nil {
		return c.Status(404).JSON(fiber.Map{"error": "Room not found"})
	}

	// Enforce room active state — suspended/archived rooms cannot be rejoined.
	// If the room is archived and the current user created it, return a special
	// response so the frontend can offer to recreate with the same slug.
	if !room.IsActive {
		if room.CreatedBy == claims.UserID {
			return c.Status(200).JSON(fiber.Map{
				"status":   "archived_owned",
				"name":     room.Name,
				"mode":     room.Mode,
				"isPublic": room.IsPublic,
				"settings": room.Settings,
			})
		}
		return c.Status(fiber.StatusGone).JSON(fiber.Map{"error": "room is no longer active"})
	}

	// Enforce private room access — non-creators must be approved participants
	if !room.IsPublic && room.CreatedBy != claims.UserID {
		isParticipant, err := h.roomRepo.IsParticipant(room.ID, claims.UserID)
		if err != nil {
			log.Error().Err(err).Str("roomID", room.ID).Str("userID", claims.UserID).Msg("Failed to check room access")
			return c.Status(500).JSON(fiber.Map{"error": "Failed to check room access"})
		}
		if !isParticipant {
			if room.Settings.RequireApproval {
				return c.Status(403).JSON(fiber.Map{"error": "This room requires approval to join"})
			}
			return c.Status(403).JSON(fiber.Map{"error": "This room is private"})
		}
	}

	// Before enrollment, so a LiveKit failure leaves no participant row behind.
	if err := h.ensureLiveKitRoom(c.Context(), room); err != nil {
		log.Error().Err(err).Str("room", room.Name).Msg("LiveKit CreateRoom on join failed")
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": "Media server unavailable"})
	}

	// Enforce participant limit (atomic capacity check inside transaction)
	if err := h.roomRepo.AddParticipantWithCapacityCheck(room.ID, claims.UserID, room.MaxParticipants); err != nil {
		if errors.Is(err, models.ErrRoomFull) {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "room is full"})
		}
		if errors.Is(err, models.ErrParticipantBanned) {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "you are banned from this room"})
		}
		log.Error().Err(err).Str("roomID", room.ID).Str("userID", claims.UserID).Msg("AddParticipant failed")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to join room"})
	}

	// Dispatch webhook: participant.joined
	h.dispatchRoomEvent(c.Context(), models.EventParticipantJoined, room.ID, room.Name, claims.UserID)

	at := lkauth.NewAccessToken(h.apiKey, h.apiSecret)
	at.AddGrant(&lkauth.VideoGrant{RoomJoin: true, Room: req.RoomName, CanUpdateOwnMetadata: boolPtr(true)}).SetIdentity(claims.UserID).SetName(h.participantDisplayName(claims)).SetValidFor(livekitTokenTTL) //nolint:staticcheck // AddGrant is deprecated but VideoGrant field is not available in this version of the protocol SDK
	if meta, err := json.Marshal(map[string]interface{}{"accesses": claims.Accesses}); err == nil {
		at.SetMetadata(string(meta))
	}
	token, err := at.ToJWT()
	if err != nil {
		log.Error().Err(err).Msg("Failed to sign LiveKit join token")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to generate room token"})
	}

	adminId := room.AdminID
	if adminId == "" {
		adminId = room.CreatedBy
	}

	activeRecordingID := ""
	if h.recordingRepo != nil {
		active, err := h.recordingRepo.HasActiveRecording(room.ID)
		if err == nil && active {
			if rec, err := h.recordingRepo.GetActiveByRoom(room.ID); err == nil && rec != nil {
				activeRecordingID = rec.ID
			}
		}
	}

	return c.JSON(fiber.Map{
		"id": room.ID, "name": room.Name, "token": token, "createdBy": room.CreatedBy, "adminId": adminId, "isActive": room.IsActive,
		"isPublic": room.IsPublic, "maxParticipants": room.MaxParticipants, "expiresAt": room.ExpiresAt,
		"settings": room.Settings, settingLiveKitHost: h.clientLiveKitHost(c), "mode": room.Mode,
		"activeRecordingId": activeRecordingID,
	})
}

// CheckRoom validates that a public room exists and can be joined without enrolling a participant.
// GET /api/room/check/:roomName
//
// @Summary Check room availability
// @Description Read-only lookup for whether a room exists and is joinable.
// @Tags rooms
// @Produce json
// @Param roomName path string true "Room name"
// @Success 200 {object} map[string]interface{} "{exists, name}"
// @Failure 400 {object} ErrorResponse "Invalid room name"
// @Failure 403 {object} ErrorResponse "Private or full"
// @Failure 404 {object} ErrorResponse "Room not found"
// @Failure 410 {object} ErrorResponse "Room inactive"
// @Router /room/check/{roomName} [get]
func (h *RoomHandler) CheckRoom(c *fiber.Ctx) error {
	roomName := strings.ToLower(strings.TrimSpace(c.Params("roomName")))
	if roomName == "" {
		return c.Status(400).JSON(fiber.Map{"error": "Room name is required"})
	}
	if err := models.ValidateRoomName(roomName); err != nil {
		return c.Status(400).JSON(fiber.Map{"error": err.Error()})
	}

	room, err := h.roomRepo.GetRoomByName(roomName)
	if err != nil {
		log.Error().Err(err).Str("room", roomName).Msg("Failed to look up room")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to look up room"})
	}
	if room == nil {
		return c.Status(404).JSON(fiber.Map{"error": "Room not found"})
	}
	if !room.IsActive {
		return c.Status(fiber.StatusGone).JSON(fiber.Map{"error": "room is no longer active"})
	}
	if !room.IsPublic {
		return c.Status(403).JSON(fiber.Map{"error": "This room is private"})
	}

	count, err := h.roomRepo.GetParticipantCount(room.ID)
	if err != nil {
		log.Error().Err(err).Str("roomID", room.ID).Msg("Failed to count participants")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to look up room"})
	}
	if count >= room.MaxParticipants {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "room is full"})
	}

	return c.JSON(fiber.Map{"exists": true, "name": room.Name})
}

type GuestJoinRoomRequest struct {
	RoomName  string `json:"roomName"`
	GuestName string `json:"guestName"`
}

type RefreshLiveKitTokenRequest struct {
	RoomName string `json:"roomName"`
}

// GuestJoinRoom allows a guest to join a room without authentication.
// POST /api/room/guest-join
//
// @Summary Guest join room
// @Description Join a room as a guest without creating an account.
// @Tags rooms
// @Accept json
// @Produce json
// @Param request body GuestJoinRoomRequest true "Guest name and room name"
// @Success 200 {object} map[string]interface{} "{id, name, token, adminId, livekitHost}"
// @Failure 400 {object} ErrorResponse "Invalid request or guest name required"
// @Failure 403 {object} ErrorResponse "Registration or guest login disabled, room private, full, or guest banned"
// @Failure 404 {object} ErrorResponse "Room not found"
// @Failure 500 {object} ErrorResponse "Failed to join room"
// @Router /room/guest-join [post]
func (h *RoomHandler) GuestJoinRoom(c *fiber.Ctx) error {
	var req GuestJoinRoomRequest
	if err := c.BodyParser(&req); err != nil {
		return c.Status(400).JSON(fiber.Map{"error": "Invalid body"})
	}
	req.RoomName = strings.ToLower(strings.TrimSpace(req.RoomName))
	req.GuestName = strings.TrimSpace(req.GuestName)

	// Sanitize guest name: strip control characters and HTML special chars
	// Must run before validation to prevent null byte and control char bypass
	req.GuestName = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '<' || r == '>' || r == '&' || r == '"' || r == '\'' {
			return -1
		}
		return r
	}, req.GuestName)

	if req.GuestName == "" {
		return c.Status(400).JSON(fiber.Map{"error": "Guest name is required"})
	}
	if len(req.GuestName) > 50 {
		return c.Status(400).JSON(fiber.Map{"error": "Guest name too long (max 50 characters)"})
	}

	// Check registration settings (mirrors AuthHandler.GuestLogin)
	if h.settingsRepo != nil {
		settings, _ := h.settingsRepo.GetSettings()
		if settings != nil {
			if !settings.RegistrationEnabled {
				return c.Status(fiber.StatusForbidden).JSON(fiber.Map{
					"error": "Registration is currently disabled",
				})
			}
			if !settings.GuestLoginEnabled {
				return c.Status(fiber.StatusForbidden).JSON(fiber.Map{
					"error": "Guest login is currently disabled",
				})
			}
		}
	}

	room, err := h.roomRepo.GetRoomByName(req.RoomName)
	if err != nil {
		log.Error().Err(err).Str("room", req.RoomName).Msg("Failed to look up room")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to look up room"})
	}
	if room == nil {
		return c.Status(404).JSON(fiber.Map{"error": "Room not found"})
	}
	if !room.IsPublic {
		return c.Status(403).JSON(fiber.Map{"error": "This room is private"})
	}

	// Enforce room active state
	if !room.IsActive {
		return c.Status(fiber.StatusGone).JSON(fiber.Map{"error": "room is no longer active"})
	}

	// Stable guest identity via signed HttpOnly cookie (enables ban stickiness).
	guestID := h.resolveGuestIdentity(c)

	// Persist a users row before room_participants — Postgres FK fk_room_participants_user
	// requires users.id to exist. This is the guest "account" used for API JWTs too.
	if h.userRepo != nil {
		if _, err := h.ensureGuestUser(guestID, req.GuestName); err != nil {
			log.Error().Err(err).Str("guestID", guestID).Msg("guest-join: failed to create guest user")
			return c.Status(500).JSON(fiber.Map{"error": "Failed to join room"})
		}
	}

	// Enforce ban for returning guests before capacity enrollment.
	if banned, bErr := h.roomRepo.IsParticipantBanned(room.ID, guestID); bErr == nil && banned {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "you are banned from this room"})
	}

	// Before enrollment, so a LiveKit failure leaves no participant row behind.
	if err := h.ensureLiveKitRoom(c.Context(), room); err != nil {
		log.Error().Err(err).Str("room", room.Name).Msg("LiveKit CreateRoom on guest join failed")
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": "Media server unavailable"})
	}

	// Atomic capacity check + participant tracking — fail closed (no LiveKit token on error).
	if err := h.roomRepo.AddParticipantWithCapacityCheck(room.ID, guestID, room.MaxParticipants); err != nil {
		if errors.Is(err, models.ErrRoomFull) {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "room is full"})
		}
		if errors.Is(err, models.ErrParticipantBanned) {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "you are banned from this room"})
		}
		log.Error().Err(err).Str("roomID", room.ID).Str("guestID", guestID).Msg("Failed to track guest participant")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to join room"})
	}
	// Dispatch webhook: participant.joined
	h.dispatchRoomEvent(c.Context(), models.EventParticipantJoined, room.ID, room.Name, guestID)

	at := lkauth.NewAccessToken(h.apiKey, h.apiSecret)
	at.AddGrant(&lkauth.VideoGrant{ //nolint:staticcheck // AddGrant is deprecated but VideoGrant field is not available in this version of the protocol SDK
		RoomJoin:             true,
		Room:                 req.RoomName,
		CanUpdateOwnMetadata: boolPtr(true),
	}).SetIdentity(guestID).SetName(req.GuestName).SetValidFor(livekitTokenTTL)
	token, err := at.ToJWT()
	if err != nil {
		log.Error().Err(err).Msg("Failed to sign LiveKit guest token")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to generate room token"})
	}

	adminId := room.AdminID
	if adminId == "" {
		adminId = room.CreatedBy
	}

	activeRecordingID := ""
	if h.recordingRepo != nil {
		active, err := h.recordingRepo.HasActiveRecording(room.ID)
		if err == nil && active {
			if rec, err := h.recordingRepo.GetActiveByRoom(room.ID); err == nil && rec != nil {
				activeRecordingID = rec.ID
			}
		}
	}

	out := fiber.Map{
		"id": room.ID, "name": room.Name, "token": token, "adminId": adminId,
		"isPublic":          room.IsPublic,
		"settings":          room.Settings,
		settingLiveKitHost:  h.clientLiveKitHost(c),
		"activeRecordingId": activeRecordingID,
	}
	// Issue Bedrud JWT for the stable guest identity so guests can call room APIs
	// (WebXDC ticket mint, status updates, …). LiveKit token alone is not enough.
	if access, refresh, err := h.ensureGuestAPIAuth(guestID, req.GuestName); err != nil {
		log.Warn().Err(err).Str("guestID", guestID).Msg("guest-join: failed to issue API tokens (LiveKit join still ok)")
	} else if access != "" {
		out["accessToken"] = access
		out["refreshToken"] = refresh
		out["tokens"] = fiber.Map{
			"accessToken":  access,
			"refreshToken": refresh,
		}
	}
	return c.JSON(out)
}

// ensureGuestUser creates or updates the users row for a guest LiveKit identity.
// Must run before inserting room_participants (FK to users.id).
func (h *RoomHandler) ensureGuestUser(guestID, displayName string) (*models.User, error) {
	if h.userRepo == nil || guestID == "" {
		return nil, errors.New("guest API auth unavailable")
	}
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		displayName = "Guest"
	}
	user, gerr := h.userRepo.GetUserByID(guestID)
	if gerr != nil {
		return nil, gerr
	}
	if user == nil {
		user = &models.User{
			ID:        guestID,
			Email:     guestID + "@bedrud.guest",
			Name:      displayName,
			Provider:  models.ProviderGuest,
			Accesses:  models.StringArray{string(models.AccessGuest)},
			IsActive:  true,
			CreatedAt: time.Now(),
			UpdatedAt: time.Now(),
		}
		if cerr := h.userRepo.CreateUser(user); cerr != nil {
			// Race: another join created the same id — re-fetch.
			user, gerr = h.userRepo.GetUserByID(guestID)
			if gerr != nil || user == nil {
				return nil, cerr
			}
		}
		return user, nil
	}
	if displayName != "" && user.Name != displayName {
		user.Name = displayName
		_ = h.userRepo.UpdateUser(user)
	}
	return user, nil
}

// ensureGuestAPIAuth creates/updates a guest user row and returns JWT access+refresh.
// UserID matches LiveKit identity (guest-*) so room participant checks align.
func (h *RoomHandler) ensureGuestAPIAuth(guestID, displayName string) (accessToken, refreshToken string, err error) {
	user, err := h.ensureGuestUser(guestID, displayName)
	if err != nil {
		return "", "", err
	}
	cfg := config.GetSafe()
	if cfg == nil || cfg.Auth.JWTSecret == "" {
		return "", "", errors.New("auth not configured")
	}

	accessToken, refreshToken, err = auth.GenerateTokenPair(
		user.ID, user.Email, user.Name, user.Provider, user.Accesses, cfg, nil,
	)
	if err != nil {
		return "", "", err
	}
	if err := h.userRepo.UpdateRefreshToken(user.ID, refreshToken); err != nil {
		log.Warn().Err(err).Str("guestID", guestID).Msg("guest-join: failed to store refresh token")
		// Access token is still usable until expiry.
	}
	return accessToken, refreshToken, nil
}

// RefreshLiveKitToken generates a new LiveKit token for an existing room session.
// POST /api/room/refresh-token
//
// @Summary Refresh LiveKit token
// @Description Generate a new LiveKit token for an existing room session.
// @Tags rooms
// @Accept json
// @Produce json
// @Param request body RefreshLiveKitTokenRequest true "Room name"
// @Success 200 {object} map[string]interface{} "{token}"
// @Failure 400 {object} ErrorResponse "Invalid request"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 404 {object} ErrorResponse "Room not found"
// @Failure 500 {object} ErrorResponse "Failed to refresh token"
// @Router /room/refresh-token [post]
func (h *RoomHandler) RefreshLiveKitToken(c *fiber.Ctx) error {
	var req RefreshLiveKitTokenRequest
	if err := c.BodyParser(&req); err != nil {
		return c.Status(400).JSON(fiber.Map{"error": "Invalid body"})
	}
	req.RoomName = strings.ToLower(strings.TrimSpace(req.RoomName))
	if req.RoomName == "" {
		return c.Status(400).JSON(fiber.Map{"error": "roomName required"})
	}

	claims := c.Locals("user").(*auth.Claims)

	room, err := h.roomRepo.GetRoomByName(req.RoomName)
	if err != nil {
		log.Error().Err(err).Str("room", req.RoomName).Msg("Failed to look up room")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to look up room"})
	}
	if room == nil {
		return c.Status(404).JSON(fiber.Map{"error": "Room not found"})
	}
	if !room.IsActive {
		return c.Status(fiber.StatusGone).JSON(fiber.Map{"error": "room is no longer active"})
	}

	// Banned participants cannot refresh tokens (public or private).
	if banned, err := h.roomRepo.IsParticipantBanned(room.ID, claims.UserID); err == nil && banned {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "you are banned from this room"})
	}

	// Enforce private room access — only creator or approved participants can refresh
	if !room.IsPublic && room.CreatedBy != claims.UserID {
		isParticipant, err := h.roomRepo.IsParticipant(room.ID, claims.UserID)
		if err != nil {
			log.Error().Err(err).Str("roomID", room.ID).Str("userID", claims.UserID).Msg("Failed to check room access")
			return c.Status(500).JSON(fiber.Map{"error": "Failed to check room access"})
		}
		if !isParticipant {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "This room is private"})
		}
	}

	at := lkauth.NewAccessToken(h.apiKey, h.apiSecret)
	at.AddGrant(&lkauth.VideoGrant{RoomJoin: true, Room: req.RoomName, CanUpdateOwnMetadata: boolPtr(true)}).SetIdentity(claims.UserID).SetName(h.participantDisplayName(claims)).SetValidFor(livekitTokenTTL) //nolint:staticcheck // AddGrant is deprecated but VideoGrant field is not available in this version of the protocol SDK
	if meta, err := json.Marshal(map[string]interface{}{"accesses": claims.Accesses}); err == nil {
		at.SetMetadata(string(meta))
	}
	token, err := at.ToJWT()
	if err != nil {
		log.Error().Err(err).Msg("Failed to sign LiveKit refresh token")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to generate token"})
	}

	return c.JSON(fiber.Map{"token": token})
}

func generateShortID() string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	const charLen = len(chars)             // 36
	const maxValid = 256 - (256 % charLen) // 252, rejection threshold

	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())[:8]
	}
	for i, v := range b {
		// Rejection sampling: retry biased values (4 of 256)
		for int(v) >= maxValid {
			if _, err := rand.Read(b[i : i+1]); err != nil {
				v = byte(int(v) % charLen)
				break
			}
			v = b[i]
		}
		b[i] = chars[int(v)%charLen]
	}
	return string(b)
}

const guestIDCookie = "bedrud_guest_id"

// guestIDMAC returns HMAC-SHA256 hex of guestID with secret.
func guestIDMAC(secret, guestID string) string {
	m := hmac.New(sha256.New, []byte(secret))
	_, _ = m.Write([]byte(guestID))
	return hex.EncodeToString(m.Sum(nil))
}

// parseGuestIDCookie validates cookie value "guest-<id>.<mac>".
func parseGuestIDCookie(secret, raw string) (string, bool) {
	if secret == "" || raw == "" {
		return "", false
	}
	dot := strings.LastIndex(raw, ".")
	if dot <= 0 || dot >= len(raw)-1 {
		return "", false
	}
	id, mac := raw[:dot], raw[dot+1:]
	if !strings.HasPrefix(id, "guest-") || len(id) > 64 {
		return "", false
	}
	expected := guestIDMAC(secret, id)
	if !hmac.Equal([]byte(mac), []byte(expected)) {
		return "", false
	}
	return id, true
}

// resolveGuestIdentity returns a stable guest-* identity from signed cookie or mints one.
func (h *RoomHandler) resolveGuestIdentity(c *fiber.Ctx) string {
	if h.guestIDSecret != "" {
		if id, ok := parseGuestIDCookie(h.guestIDSecret, c.Cookies(guestIDCookie)); ok {
			return id
		}
	}
	id := "guest-" + generateShortID()
	if h.guestIDSecret != "" {
		val := id + "." + guestIDMAC(h.guestIDSecret, id)
		c.Cookie(&fiber.Cookie{
			Name:     guestIDCookie,
			Value:    val,
			MaxAge:   30 * 24 * 3600, // 30 days — ban stickiness across visits
			HTTPOnly: true,
			Secure:   h.secureCookies,
			SameSite: "Lax",
			Path:     "/",
		})
	}
	return id
}

// ListRooms returns rooms created by the authenticated user.
// GET /api/room/list
//
// @Summary List rooms
// @Description List all rooms created by the authenticated user.
// @Tags rooms
// @Accept json
// @Produce json
// @Success 200 {array} models.Room "List of rooms"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 500 {object} ErrorResponse "Failed to list rooms"
// @Router /room/list [get]
func (h *RoomHandler) ListRooms(c *fiber.Ctx) error {
	claims := c.Locals("user").(*auth.Claims)
	rooms, err := h.roomRepo.GetLatestRoomsCreatedByUser(claims.UserID)
	if err != nil {
		log.Error().Err(err).Str("userID", claims.UserID).Msg("Failed to list rooms")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to list rooms"})
	}
	if rooms == nil {
		rooms = []models.Room{}
	}
	return c.JSON(rooms)
}

// ListArchivedRooms returns archived rooms for the current user with recording counts.
// GET /api/room/archived
//
// @Summary List archived rooms
// @Description List archived/deleted rooms belonging to the authenticated user, with recording counts.
// @Tags rooms
// @Accept json
// @Produce json
// @Param page query int false "Page number" default(1)
// @Param limit query int false "Items per page" default(50)
// @Success 200 {object} map[string]interface{} "{rooms, total, page, limit}"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 500 {object} ErrorResponse "Failed to list archived rooms"
// @Router /room/archived [get]
func (h *RoomHandler) ListArchivedRooms(c *fiber.Ctx) error {
	claims := c.Locals("user").(*auth.Claims)

	page, _ := strconv.Atoi(c.Query("page", "1"))
	if page < 1 {
		page = 1
	}
	limit, _ := strconv.Atoi(c.Query("limit", "20"))
	if limit < 1 || limit > 100 {
		limit = 20
	}

	rooms, total, err := h.roomRepo.GetArchivedRoomsByUserPaginated(claims.UserID, page, limit)
	if err != nil {
		log.Error().Err(err).Str("userID", claims.UserID).Msg("Failed to list archived rooms")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to list archived rooms"})
	}

	type ArchivedRoomDetail struct {
		ID             string    `json:"id"`
		Name           string    `json:"name"`
		CreatedAt      time.Time `json:"createdAt"`
		DeletedAt      time.Time `json:"deletedAt"`
		RecordingCount int       `json:"recordingCount"`
	}

	enriched := make([]ArchivedRoomDetail, 0, len(rooms))
	for i := range rooms {
		room := &rooms[i]
		// TODO oncoming feature: recording count from recordingRepo
		count, _ := h.recordingRepo.CountByRoom(room.ID)
		detail := ArchivedRoomDetail{
			ID:             room.ID,
			Name:           room.Name,
			CreatedAt:      room.CreatedAt,
			RecordingCount: int(count),
		}
		if room.DeletedAt != nil {
			detail.DeletedAt = *room.DeletedAt
		}
		enriched = append(enriched, detail)
	}

	return c.JSON(fiber.Map{
		"rooms": enriched,
		"total": total,
		"page":  page,
		"limit": limit,
	})
}

func (h *RoomHandler) sendSystemMessage(ctx context.Context, roomName, event, actor, target string) {
	type sysMsg struct {
		Type   string `json:"type"`
		Event  string `json:"event"`
		Actor  string `json:"actor"`
		Target string `json:"target"`
	}
	b, _ := json.Marshal(sysMsg{Type: "system", Event: event, Actor: actor, Target: target})
	topic := "system"
	_, _ = h.client.SendData(ctx, &livekit.SendDataRequest{
		Room:  roomName,
		Data:  b,
		Kind:  livekit.DataPacket_RELIABLE,
		Topic: &topic,
	})
}

// sendTargetedSystemMessage sends a system data message to only the target identity.
func (h *RoomHandler) sendTargetedSystemMessage(ctx context.Context, roomName, event, actor, target string) {
	type sysMsg struct {
		Type   string `json:"type"`
		Event  string `json:"event"`
		Actor  string `json:"actor"`
		Target string `json:"target"`
	}
	b, _ := json.Marshal(sysMsg{Type: "system", Event: event, Actor: actor, Target: target})
	topic := "system"
	_, _ = h.client.SendData(ctx, &livekit.SendDataRequest{
		Room:                  roomName,
		Data:                  b,
		Kind:                  livekit.DataPacket_RELIABLE,
		Topic:                 &topic,
		DestinationIdentities: []string{target},
	})
}

// resolveRoom loads a room by ID and returns (room, adminId, error response). Returns nil room + wrote response on error.
func (h *RoomHandler) resolveRoom(c *fiber.Ctx, roomID string) (*models.Room, string, error) {
	room, err := h.roomRepo.GetRoom(roomID)
	if err != nil {
		log.Error().Err(err).Str("roomId", roomID).Msg("Failed to look up room")
		_ = c.Status(500).JSON(fiber.Map{"error": "Failed to look up room"})
		return nil, "", err
	}
	if room == nil {
		_ = c.Status(404).JSON(fiber.Map{"error": "Room not found"})
		return nil, "", fmt.Errorf("room not found")
	}
	adminId := room.AdminID
	if adminId == "" {
		adminId = room.CreatedBy
	}
	return room, adminId, nil
}

// PromoteParticipant promotes a participant to moderator.
// POST /api/room/:roomId/promote/:identity
//
// @Summary Promote participant
// @Description Promote a participant to moderator. Room admin or superadmin only.
// @Tags rooms
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Param identity path string true "Participant identity"
// @Success 200 {object} map[string]string "{status: success}"
// @Failure 400 {object} ErrorResponse "Cannot target yourself"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 403 {object} ErrorResponse "Insufficient permissions"
// @Failure 404 {object} ErrorResponse "Participant not found"
// @Failure 500 {object} ErrorResponse "Failed to update participant"
// @Router /room/{roomId}/promote/{identity} [post]
// PromoteParticipant remains room-admin / superadmin only (not room-scoped moderators).
// Moderators can kick/mute but cannot elevate others.
func (h *RoomHandler) PromoteParticipant(c *fiber.Ctx) error {
	roomID, identity := c.Params("roomId"), c.Params("identity")
	claims := c.Locals("user").(*auth.Claims)
	room, adminId, err := h.resolveRoom(c, roomID)
	if err != nil {
		return nil
	}
	if claims.UserID != adminId && !containsAccess(claims.Accesses, "superadmin") {
		return c.Status(403).JSON(fiber.Map{"error": "Insufficient permissions"})
	}
	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomAdmin: true, Room: room.Name})
	p, err := h.client.GetParticipant(ctx, &livekit.RoomParticipantIdentity{Room: room.Name, Identity: identity})
	if err != nil {
		return c.Status(404).JSON(fiber.Map{"error": "Participant not found"})
	}
	var meta map[string]interface{}
	if err := json.Unmarshal([]byte(p.Metadata), &meta); err != nil || meta == nil {
		meta = map[string]interface{}{}
	}
	accesses, _ := meta["accesses"].([]interface{})
	for _, a := range accesses {
		if a == "moderator" {
			return c.JSON(fiber.Map{"status": "already_moderator"})
		}
	}
	meta["accesses"] = append(accesses, "moderator")
	newMeta, _ := json.Marshal(meta)
	_, err = h.client.UpdateParticipant(ctx, &livekit.UpdateParticipantRequest{
		Room: room.Name, Identity: identity, Metadata: string(newMeta),
	})
	if err != nil {
		log.Error().Err(err).Msg("LK UpdateParticipant failed (promote)")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to update participant"})
	}
	// Persist room-scoped moderator flag in DB so isRoomModerator checks work.
	if err := h.roomRepo.SetRoomModerator(room.ID, identity, true); err != nil {
		log.Error().Err(err).Msg("Failed to persist moderator flag")
	}
	return c.JSON(fiber.Map{"status": "success"})
}

// DemoteParticipant demotes a moderator back to participant.
// POST /api/room/:roomId/demote/:identity
//
// @Summary Demote participant
// @Description Demote a moderator back to regular participant. Room admin or superadmin only.
// @Tags rooms
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Param identity path string true "Participant identity"
// @Success 200 {object} map[string]string "{status: success}"
// @Failure 400 {object} ErrorResponse "Cannot target yourself"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 403 {object} ErrorResponse "Insufficient permissions"
// @Failure 404 {object} ErrorResponse "Participant not found"
// @Failure 500 {object} ErrorResponse "Failed to update participant"
// @Router /room/{roomId}/demote/{identity} [post]
func (h *RoomHandler) DemoteParticipant(c *fiber.Ctx) error {
	roomID, identity := c.Params("roomId"), c.Params("identity")
	claims := c.Locals("user").(*auth.Claims)
	room, adminId, err := h.resolveRoom(c, roomID)
	if err != nil {
		return nil
	}
	if claims.UserID != adminId && !containsAccess(claims.Accesses, "superadmin") {
		return c.Status(403).JSON(fiber.Map{"error": "Insufficient permissions"})
	}
	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomAdmin: true, Room: room.Name})
	p, err := h.client.GetParticipant(ctx, &livekit.RoomParticipantIdentity{Room: room.Name, Identity: identity})
	if err != nil {
		return c.Status(404).JSON(fiber.Map{"error": "Participant not found"})
	}
	var meta map[string]interface{}
	if err := json.Unmarshal([]byte(p.Metadata), &meta); err != nil || meta == nil {
		meta = map[string]interface{}{}
	}
	accesses, _ := meta["accesses"].([]interface{})
	filtered := make([]interface{}, 0, len(accesses))
	for _, a := range accesses {
		if a != "moderator" {
			filtered = append(filtered, a)
		}
	}
	meta["accesses"] = filtered
	newMeta, _ := json.Marshal(meta)
	_, err = h.client.UpdateParticipant(ctx, &livekit.UpdateParticipantRequest{
		Room: room.Name, Identity: identity, Metadata: string(newMeta),
	})
	if err != nil {
		log.Error().Err(err).Msg("LK UpdateParticipant failed (demote)")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to update participant"})
	}
	// Clear room-scoped moderator flag in DB.
	if err := h.roomRepo.SetRoomModerator(room.ID, identity, false); err != nil {
		log.Error().Err(err).Msg("Failed to clear moderator flag")
	}
	return c.JSON(fiber.Map{"status": "success"})
}

// BlockChat blocks a participant from sending chat messages.
// POST /api/room/:roomId/chat/:identity/block
//
// @Summary Block participant chat
// @Description Block a participant from sending chat messages. Moderator access required.
// @Tags rooms
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Param identity path string true "Participant identity"
// @Success 200 {object} map[string]string "{status: success}"
// @Failure 400 {object} ErrorResponse "Cannot target yourself"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 403 {object} ErrorResponse "Not authorized"
// @Failure 404 {object} ErrorResponse "Participant not found"
// @Failure 500 {object} ErrorResponse "Failed to update participant"
// @Router /room/{roomId}/chat/{identity}/block [post]
func (h *RoomHandler) BlockChat(c *fiber.Ctx) error {
	roomID, identity := c.Params("roomId"), c.Params("identity")
	claims := c.Locals("user").(*auth.Claims)
	room, adminId, err := h.resolveRoom(c, roomID)
	if err != nil {
		return nil
	}
	if !isRoomModerator(claims, adminId, room.ID, h.roomRepo) {
		return c.Status(403).JSON(fiber.Map{"error": "not authorized for this room"})
	}
	if identity == claims.UserID {
		return c.Status(400).JSON(fiber.Map{"error": "Cannot perform this action on yourself"})
	}
	if identity == adminId {
		return c.Status(403).JSON(fiber.Map{"error": "Cannot target the room admin"})
	}
	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomAdmin: true, Room: room.Name})
	p, err := h.client.GetParticipant(ctx, &livekit.RoomParticipantIdentity{Room: room.Name, Identity: identity})
	if err != nil {
		return c.Status(404).JSON(fiber.Map{"error": "Participant not found"})
	}
	var meta map[string]interface{}
	if err := json.Unmarshal([]byte(p.Metadata), &meta); err != nil || meta == nil {
		meta = map[string]interface{}{}
	}
	meta["chatBlocked"] = true
	newMeta, _ := json.Marshal(meta)
	_, err = h.client.UpdateParticipant(ctx, &livekit.UpdateParticipantRequest{
		Room: room.Name, Identity: identity, Metadata: string(newMeta),
	})
	if err != nil {
		log.Error().Err(err).Msg("LK UpdateParticipant failed (block chat)")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to update participant"})
	}
	return c.JSON(fiber.Map{"status": "success"})
}

// DeafenParticipant deafens a participant.
// POST /api/room/:roomId/deafen/:identity
//
// @Summary Deafen participant
// @Description Deafen a participant in the room. Moderator access required.
// @Tags rooms
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Param identity path string true "Participant identity"
// @Success 200 {object} map[string]string "{status: success}"
// @Failure 400 {object} ErrorResponse "Cannot target yourself"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 403 {object} ErrorResponse "Not authorized"
// @Failure 500 {object} ErrorResponse "Failed"
// @Router /room/{roomId}/deafen/{identity} [post]
func (h *RoomHandler) DeafenParticipant(c *fiber.Ctx) error {
	roomID, identity := c.Params("roomId"), c.Params("identity")
	claims := c.Locals("user").(*auth.Claims)
	room, adminId, err := h.resolveRoom(c, roomID)
	if err != nil {
		return nil
	}
	if !isRoomModerator(claims, adminId, room.ID, h.roomRepo) {
		return c.Status(403).JSON(fiber.Map{"error": "not authorized for this room"})
	}
	if identity == claims.UserID {
		return c.Status(400).JSON(fiber.Map{"error": "Cannot perform this action on yourself"})
	}
	if identity == adminId {
		return c.Status(403).JSON(fiber.Map{"error": "Cannot target the room admin"})
	}
	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomAdmin: true, Room: room.Name})
	h.sendTargetedSystemMessage(ctx, room.Name, "deafen", claims.UserID, identity)
	return c.JSON(fiber.Map{"status": "success"})
}

// UndeafenParticipant undeafens a participant.
// POST /api/room/:roomId/undeafen/:identity
//
// @Summary Undeafen participant
// @Description Undeafen a participant in the room. Moderator access required.
// @Tags rooms
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Param identity path string true "Participant identity"
// @Success 200 {object} map[string]string "{status: success}"
// @Failure 400 {object} ErrorResponse "Cannot target yourself"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 403 {object} ErrorResponse "Not authorized"
// @Failure 500 {object} ErrorResponse "Failed"
// @Router /room/{roomId}/undeafen/{identity} [post]
func (h *RoomHandler) UndeafenParticipant(c *fiber.Ctx) error {
	roomID, identity := c.Params("roomId"), c.Params("identity")
	claims := c.Locals("user").(*auth.Claims)
	room, adminId, err := h.resolveRoom(c, roomID)
	if err != nil {
		return nil
	}
	if !isRoomModerator(claims, adminId, room.ID, h.roomRepo) {
		return c.Status(403).JSON(fiber.Map{"error": "not authorized for this room"})
	}
	if identity == claims.UserID {
		return c.Status(400).JSON(fiber.Map{"error": "Cannot perform this action on yourself"})
	}
	if identity == adminId {
		return c.Status(403).JSON(fiber.Map{"error": "Cannot target the room admin"})
	}
	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomAdmin: true, Room: room.Name})
	h.sendTargetedSystemMessage(ctx, room.Name, "undeafen", claims.UserID, identity)
	return c.JSON(fiber.Map{"status": "success"})
}

// AskParticipantAction asks a participant to unmute or turn on camera.
// POST /api/room/:roomId/ask/:identity/:action
//
// @Summary Ask participant action
// @Description Ask a participant to unmute or enable camera. Action must be "unmute" or "camera". Moderator access required.
// @Tags rooms
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Param identity path string true "Participant identity"
// @Param action path string true "Action: unmute or camera"
// @Success 200 {object} map[string]string "{status: success}"
// @Failure 400 {object} ErrorResponse "Unknown action or cannot target yourself"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 403 {object} ErrorResponse "Not authorized"
// @Failure 500 {object} ErrorResponse "Failed"
// @Router /room/{roomId}/ask/{identity}/{action} [post]
func (h *RoomHandler) AskParticipantAction(c *fiber.Ctx) error {
	roomID, identity, action := c.Params("roomId"), c.Params("identity"), c.Params("action")
	if action != "unmute" && action != "camera" {
		return c.Status(400).JSON(fiber.Map{"error": "Unknown action"})
	}
	claims := c.Locals("user").(*auth.Claims)
	room, adminId, err := h.resolveRoom(c, roomID)
	if err != nil {
		return nil
	}
	if !isRoomModerator(claims, adminId, room.ID, h.roomRepo) {
		return c.Status(403).JSON(fiber.Map{"error": "not authorized for this room"})
	}
	if identity == claims.UserID {
		return c.Status(400).JSON(fiber.Map{"error": "Cannot perform this action on yourself"})
	}
	if identity == adminId {
		return c.Status(403).JSON(fiber.Map{"error": "Cannot target the room admin"})
	}
	event := "ask_" + action
	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomAdmin: true, Room: room.Name})
	h.sendTargetedSystemMessage(ctx, room.Name, event, claims.UserID, identity)
	return c.JSON(fiber.Map{"status": "success"})
}

// SpotlightParticipant spotlights a participant for all room members.
// POST /api/room/:roomId/spotlight/:identity
//
// @Summary Spotlight participant
// @Description Spotlight (pin) a participant for all room members. Moderator access required.
// @Tags rooms
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Param identity path string true "Participant identity"
// @Success 200 {object} map[string]string "{status: success}"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 403 {object} ErrorResponse "Not authorized"
// @Failure 500 {object} ErrorResponse "Failed"
// @Router /room/{roomId}/spotlight/{identity} [post]
func (h *RoomHandler) SpotlightParticipant(c *fiber.Ctx) error {
	roomID, identity := c.Params("roomId"), c.Params("identity")
	claims := c.Locals("user").(*auth.Claims)
	room, adminId, err := h.resolveRoom(c, roomID)
	if err != nil {
		return nil
	}
	if !isRoomModerator(claims, adminId, room.ID, h.roomRepo) {
		return c.Status(403).JSON(fiber.Map{"error": "not authorized for this room"})
	}
	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomAdmin: true, Room: room.Name})
	// Broadcast to entire room so all clients pin this participant
	h.sendSystemMessage(ctx, room.Name, "spotlight", claims.UserID, identity)
	return c.JSON(fiber.Map{"status": "success"})
}

// StopScreenShare stops a participant's screen share.
// POST /api/room/:roomId/screenshare/:identity/stop
//
// @Summary Stop screen share
// @Description Force-stop a participant's screen sharing. Moderator access required.
// @Tags rooms
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Param identity path string true "Participant identity"
// @Success 200 {object} map[string]string "{status: success}"
// @Failure 400 {object} ErrorResponse "Cannot target yourself"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 403 {object} ErrorResponse "Not authorized"
// @Failure 404 {object} ErrorResponse "Participant not found"
// @Failure 500 {object} ErrorResponse "Failed"
// @Router /room/{roomId}/screenshare/{identity}/stop [post]
func (h *RoomHandler) StopScreenShare(c *fiber.Ctx) error {
	roomID, identity := c.Params("roomId"), c.Params("identity")
	claims := c.Locals("user").(*auth.Claims)
	room, adminId, err := h.resolveRoom(c, roomID)
	if err != nil {
		return nil
	}
	if !isRoomModerator(claims, adminId, room.ID, h.roomRepo) {
		return c.Status(403).JSON(fiber.Map{"error": "not authorized for this room"})
	}
	if identity == claims.UserID {
		return c.Status(400).JSON(fiber.Map{"error": "Cannot perform this action on yourself"})
	}
	if identity == adminId {
		return c.Status(403).JSON(fiber.Map{"error": "Cannot target the room admin"})
	}
	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomAdmin: true, Room: room.Name})
	p, err := h.client.GetParticipant(ctx, &livekit.RoomParticipantIdentity{Room: room.Name, Identity: identity})
	if err != nil {
		return c.Status(404).JSON(fiber.Map{"error": "Participant not found"})
	}
	for _, track := range p.Tracks {
		if track.Source == livekit.TrackSource_SCREEN_SHARE || track.Source == livekit.TrackSource_SCREEN_SHARE_AUDIO {
			if _, err := h.client.MutePublishedTrack(ctx, &livekit.MuteRoomTrackRequest{
				Room: room.Name, Identity: identity, TrackSid: track.Sid, Muted: true,
			}); err != nil {
				log.Warn().Err(err).Str("room", room.Name).Str("identity", identity).Str("track", track.Sid).Msg("Failed to mute screen share track")
			}
		}
	}
	return c.JSON(fiber.Map{"status": "success"})
}

// GetParticipantInfo returns detailed participant info including tracks.
// GET /api/room/:roomId/participant/:identity/info
//
// @Summary Get participant info
// @Description Get detailed participant info including track status. Self-access or moderator access required.
// @Tags rooms
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Param identity path string true "Participant identity"
// @Success 200 {object} map[string]interface{} "{identity, name, state, joinedAt, tracks}"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 403 {object} ErrorResponse "Not authorized"
// @Failure 404 {object} ErrorResponse "Participant not found"
// @Failure 500 {object} ErrorResponse "Failed"
// @Router /room/{roomId}/participant/{identity}/info [get]
func (h *RoomHandler) GetParticipantInfo(c *fiber.Ctx) error {
	roomID, identity := c.Params("roomId"), c.Params("identity")
	claims := c.Locals("user").(*auth.Claims)
	room, adminId, err := h.resolveRoom(c, roomID)
	if err != nil {
		return nil
	}
	// Self-access always allowed; room moderator/owner/superadmin can view anyone
	if claims.UserID != identity && !isRoomModerator(claims, adminId, room.ID, h.roomRepo) {
		return c.Status(403).JSON(fiber.Map{"error": "not authorized for this room"})
	}
	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomAdmin: true, Room: room.Name})
	p, err := h.client.GetParticipant(ctx, &livekit.RoomParticipantIdentity{Room: room.Name, Identity: identity})
	if err != nil {
		return c.Status(404).JSON(fiber.Map{"error": "Participant not found"})
	}
	type TrackInfo struct {
		Sid    string `json:"sid"`
		Type   string `json:"type"`
		Source string `json:"source"`
		Muted  bool   `json:"muted"`
	}
	tracks := make([]TrackInfo, 0, len(p.Tracks))
	for _, t := range p.Tracks {
		tracks = append(tracks, TrackInfo{
			Sid:    t.Sid,
			Type:   t.Type.String(),
			Source: t.Source.String(),
			Muted:  t.Muted,
		})
	}
	return c.JSON(fiber.Map{
		"identity": p.Identity,
		"name":     p.Name,
		"state":    p.State.String(),
		"joinedAt": p.JoinedAt,
		"tracks":   tracks,
	})
}

func (h *RoomHandler) livekitParticipant(ctx context.Context, roomName, identity string) (*livekit.ParticipantInfo, error) {
	lkCtx := h.withAuth(ctx, &lkauth.VideoGrant{RoomAdmin: true, Room: roomName})
	return h.client.GetParticipant(lkCtx, &livekit.RoomParticipantIdentity{Room: roomName, Identity: identity})
}

// GetParticipantProfile returns display name and avatar for a participant in an active meeting.
// GET /api/room/:roomId/participant/:identity/profile
//
// @Summary Get meeting participant profile
// @Description Fetch a participant's display name, avatar and welcome sound. Caller and target must both be in the room. welcomeSoundUrl is empty while welcome sounds are off.
// @Tags rooms
// @Produce json
// @Param roomId path string true "Room ID"
// @Param identity path string true "Participant identity"
// @Success 200 {object} map[string]interface{} "{id, name, avatarUrl, welcomeSoundUrl}"
// @Failure 403 {object} ErrorResponse "Not in meeting"
// @Failure 404 {object} ErrorResponse "Participant not found"
// @Router /room/{roomId}/participant/{identity}/profile [get]
//nolint:goconst // repeated JSON keys of one response shape
func (h *RoomHandler) GetParticipantProfile(c *fiber.Ctx) error {
	roomID, identity := c.Params("roomId"), c.Params("identity")
	claims := c.Locals("user").(*auth.Claims)
	room, _, err := h.resolveRoom(c, roomID)
	if err != nil {
		return nil
	}

	if _, err := h.livekitParticipant(c.Context(), room.Name, claims.UserID); err != nil {
		return c.Status(403).JSON(fiber.Map{"error": "You must be in this meeting"})
	}

	target, err := h.livekitParticipant(c.Context(), room.Name, identity)
	if err != nil {
		return c.Status(404).JSON(fiber.Map{"error": "Participant not found in meeting"})
	}

	if strings.HasPrefix(identity, "guest-") {
		name := strings.TrimSpace(target.Name)
		if name == "" {
			name = identity
		}
		return c.JSON(fiber.Map{
			"id":              identity,
			"name":            name,
			"avatarUrl":       "",
			"welcomeSoundUrl": "",
		})
	}

	u, dbErr := h.userRepo.GetUserByID(identity)
	if dbErr != nil || u == nil {
		name := strings.TrimSpace(target.Name)
		if name == "" {
			name = identity
		}
		return c.JSON(fiber.Map{
			"id":              identity,
			"name":            name,
			"avatarUrl":       "",
			"welcomeSoundUrl": "",
		})
	}

	name := strings.TrimSpace(u.Name)
	if name == "" {
		name = strings.TrimSpace(target.Name)
	}
	if name == "" {
		name = identity
	}

	// The server decides who hears a clip, so the admin and room switches hold even against stale clients.
	welcomeSoundURL := ""
	if h.welcomeSoundsEnabled() && room.Settings.WelcomeSoundsAllowed() {
		welcomeSoundURL = u.WelcomeSoundURL
	}

	return c.JSON(fiber.Map{
		"id":              identity,
		"name":            name,
		"avatarUrl":       u.AvatarURL,
		"welcomeSoundUrl": welcomeSoundURL,
	})
}

// GetRoomPresence returns people currently connected to the LiveKit room (for pre-join welcome UI).
// GET /api/room/:roomId/presence
func (h *RoomHandler) GetRoomPresence(c *fiber.Ctx) error {
	roomID := c.Params("roomId")
	room, err := h.roomRepo.GetRoom(roomID)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to fetch room"})
	}
	if room == nil {
		return c.Status(404).JSON(fiber.Map{"error": "Room not found"})
	}

	countOnly := c.Query("countOnly") == "1" || c.Query("countOnly") == queryTrue

	type presenceParticipant struct {
		Identity  string `json:"identity"`
		Name      string `json:"name"`
		AvatarURL string `json:"avatarUrl"`
	}

	// Identity lists require authentication. Public countOnly may return a count only.
	if !countOnly {
		raw := c.Locals("user")
		if raw == nil {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "Unauthorized"})
		}
		if _, ok := raw.(*auth.Claims); !ok {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "Unauthorized"})
		}
	}

	if !room.IsPublic {
		if countOnly {
			return c.Status(404).JSON(fiber.Map{"error": "Room not found"})
		}
		return c.JSON(fiber.Map{"participants": []presenceParticipant{}})
	}

	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomAdmin: true, Room: room.Name})
	resp, err := h.client.ListParticipants(ctx, &livekit.ListParticipantsRequest{Room: room.Name})
	if err != nil {
		if countOnly {
			return c.JSON(fiber.Map{"count": 0})
		}
		return c.JSON(fiber.Map{"participants": []presenceParticipant{}})
	}

	if countOnly {
		return c.JSON(fiber.Map{"count": len(resp.Participants)})
	}

	participants := make([]presenceParticipant, 0, len(resp.Participants))
	for _, p := range resp.Participants {
		name := strings.TrimSpace(p.Name)
		avatarURL := ""
		if !strings.HasPrefix(p.Identity, "guest-") {
			if u, dbErr := h.userRepo.GetUserByID(p.Identity); dbErr == nil && u != nil {
				if name == "" {
					name = strings.TrimSpace(u.Name)
				}
				avatarURL = u.AvatarURL
			}
		}
		if name == "" {
			name = p.Identity
		}
		participants = append(participants, presenceParticipant{
			Identity:  p.Identity,
			Name:      name,
			AvatarURL: avatarURL,
		})
	}

	return c.JSON(fiber.Map{"participants": participants})
}

// KickParticipant kicks a participant from the room.
// POST /api/room/:roomId/kick/:identity
//
// @Summary Kick participant
// @Description Kick a participant from the room. Room admin or superadmin only.
// @Tags rooms
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Param identity path string true "Participant identity"
// @Success 200 {object} map[string]string "{status: success}"
// @Failure 400 {object} ErrorResponse "Cannot target yourself"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 403 {object} ErrorResponse "Insufficient permissions"
// @Failure 404 {object} ErrorResponse "Participant not found"
// @Failure 500 {object} ErrorResponse "Failed to remove participant"
// @Router /room/{roomId}/kick/{identity} [post]
// KickParticipant: room admin, room-scoped moderator, or superadmin.
func (h *RoomHandler) KickParticipant(c *fiber.Ctx) error {
	roomID, identity := c.Params("roomId"), c.Params("identity")
	claims := c.Locals("user").(*auth.Claims)
	room, err := h.roomRepo.GetRoom(roomID)
	if err != nil {
		log.Error().Err(err).Str("roomId", roomID).Msg("Failed to look up room")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to look up room"})
	}
	if room == nil {
		return c.SendStatus(404)
	}
	adminId := room.AdminID
	if adminId == "" {
		adminId = room.CreatedBy
	}
	if !isRoomModerator(claims, adminId, room.ID, h.roomRepo) {
		return c.Status(403).JSON(fiber.Map{"error": "Insufficient permissions"})
	}
	// Prevent self-targeting
	if identity == claims.UserID {
		return c.Status(400).JSON(fiber.Map{"error": "Cannot perform this action on yourself"})
	}
	// Prevent targeting the room admin
	if identity == adminId {
		return c.Status(403).JSON(fiber.Map{"error": "Cannot kick the room admin"})
	}
	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomAdmin: true, Room: room.Name})
	_, err = h.client.RemoveParticipant(ctx, &livekit.RoomParticipantIdentity{Room: room.Name, Identity: identity})
	if err != nil {
		log.Error().Err(err).Msg("LK RemoveParticipant failed (kick)")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to remove participant"})
	}
	h.sendSystemMessage(ctx, room.Name, "kick", claims.UserID, identity)
	_ = h.roomRepo.RemoveParticipant(room.ID, identity)
	return c.JSON(fiber.Map{"status": "success"})
}

// @Summary Delete room
// @Description Delete a room you created. Enqueues room deletion and returns immediately.
// @Tags rooms
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Security BearerAuth
// @Success 202 {object} map[string]interface{} "Deletion queued"
// @Failure 403 {object} ErrorResponse "Not the room creator"
// @Failure 404 {object} ErrorResponse "Room not found"
// @Failure 409 {object} ErrorResponse "Deletion already in progress"
// @Failure 500 {object} ErrorResponse "Internal server error"
// @Router /room/{roomId} [delete]
func (h *RoomHandler) DeleteRoom(c *fiber.Ctx) error {
	roomID := c.Params("roomId")
	claims := c.Locals("user").(*auth.Claims)

	room, err := h.roomRepo.GetRoom(roomID)
	if err != nil {
		log.Error().Err(err).Str("roomId", roomID).Msg("Failed to look up room")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to look up room"})
	}
	if room == nil {
		return c.Status(404).JSON(fiber.Map{"error": "Room not found"})
	}
	if room.CreatedBy != claims.UserID && !containsAccess(claims.Accesses, "superadmin") {
		return c.Status(403).JSON(fiber.Map{"error": "Only the room creator can delete this room"})
	}

	payload := queue.RoomDeletePayload{
		RoomID:        roomID,
		SystemEvent:   "room_ended",
		SystemMessage: "The meeting has been ended by the creator",
		Purge:         false, // archive — recordings preserved
	}
	// The queue itself rejects a second delete while one is still unfinished,
	// so a double click cannot end the meeting twice or fire the webhook twice.
	if err := queue.Enqueue(context.Background(), database.GetDB(), "room_delete", payload,
		queue.WithPriority(1), queue.WithMaxAttempts(3),
		queue.WithDedupeKey(roomDeleteDedupeKey(roomID, false))); err != nil {
		if errors.Is(err, queue.ErrDuplicateJob) {
			return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": "Deletion already in progress"})
		}
		log.Error().Err(err).Str("roomId", roomID).Msg("Failed to enqueue room deletion")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to queue deletion"})
	}

	// Dispatch webhook: room.ended
	h.dispatchRoomEvent(c.Context(), models.EventRoomEnded, roomID, room.Name, claims.UserID)

	return c.Status(fiber.StatusAccepted).JSON(fiber.Map{"message": "Room deletion queued"})
}

// MuteParticipant mutes a participant's audio.
// POST /api/room/:roomId/mute/:identity
//
// @Summary Mute participant
// @Description Mute a participant's audio tracks. Room admin or superadmin only.
// @Tags rooms
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Param identity path string true "Participant identity"
// @Success 200 {object} map[string]string "{status: success}"
// @Failure 400 {object} ErrorResponse "Cannot target yourself"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 403 {object} ErrorResponse "Cannot mute the room admin or insufficient permissions"
// @Failure 404 {object} ErrorResponse "Participant not found"
// @Failure 500 {object} ErrorResponse "Failed to mute"
// @Router /room/{roomId}/mute/{identity} [post]
func (h *RoomHandler) MuteParticipant(c *fiber.Ctx) error {
	roomID, identity := c.Params("roomId"), c.Params("identity")
	claims := c.Locals("user").(*auth.Claims)
	room, err := h.roomRepo.GetRoom(roomID)
	if err != nil {
		log.Error().Err(err).Str("roomId", roomID).Msg("Failed to look up room")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to look up room"})
	}
	if room == nil {
		return c.SendStatus(404)
	}
	adminId := room.AdminID
	if adminId == "" {
		adminId = room.CreatedBy
	}
	if claims.UserID != adminId && !containsAccess(claims.Accesses, "superadmin") {
		return c.Status(403).JSON(fiber.Map{"error": "Insufficient permissions"})
	}
	// Prevent self-targeting
	if identity == claims.UserID {
		return c.Status(400).JSON(fiber.Map{"error": "Cannot perform this action on yourself"})
	}
	// Prevent targeting the room admin
	if identity == adminId {
		return c.Status(403).JSON(fiber.Map{"error": "Cannot mute the room admin"})
	}
	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomAdmin: true, Room: room.Name})
	p, err := h.client.GetParticipant(ctx, &livekit.RoomParticipantIdentity{Room: room.Name, Identity: identity})
	if err != nil {
		return c.Status(404).JSON(fiber.Map{"error": "Participant not found"})
	}
	for _, track := range p.Tracks {
		if track.Type == livekit.TrackType_AUDIO {
			if _, err := h.client.MutePublishedTrack(ctx, &livekit.MuteRoomTrackRequest{
				Room: room.Name, Identity: identity, TrackSid: track.Sid, Muted: true,
			}); err != nil {
				log.Warn().Err(err).Str("room", room.Name).Str("identity", identity).Str("track", track.Sid).Msg("Failed to mute audio track")
			}
		}
	}
	return c.JSON(fiber.Map{"status": "success"})
}

// BanParticipant bans a participant from the room.
// POST /api/room/:roomId/ban/:identity
//
// @Summary Ban participant
// @Description Ban a participant from the room. Room admin or superadmin only.
// @Tags rooms
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Param identity path string true "Participant identity"
// @Success 200 {object} map[string]string "{status: success}"
// @Failure 400 {object} ErrorResponse "Cannot target yourself"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 403 {object} ErrorResponse "Cannot ban the room admin or insufficient permissions"
// @Failure 404 {object} ErrorResponse "Participant not found"
// @Failure 500 {object} ErrorResponse "Failed to ban"
// @Router /room/{roomId}/ban/{identity} [post]
func (h *RoomHandler) BanParticipant(c *fiber.Ctx) error {
	roomID, identity := c.Params("roomId"), c.Params("identity")
	claims := c.Locals("user").(*auth.Claims)
	room, err := h.roomRepo.GetRoom(roomID)
	if err != nil {
		log.Error().Err(err).Str("roomId", roomID).Msg("Failed to look up room")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to look up room"})
	}
	if room == nil {
		return c.SendStatus(404)
	}
	adminId := room.AdminID
	if adminId == "" {
		adminId = room.CreatedBy
	}
	// Ban: room admin / room moderator / superadmin (stable guest IDs make ban useful for guests).
	if !isRoomModerator(claims, adminId, room.ID, h.roomRepo) {
		return c.Status(403).JSON(fiber.Map{"error": "Insufficient permissions"})
	}
	// Prevent self-targeting
	if identity == claims.UserID {
		return c.Status(400).JSON(fiber.Map{"error": "Cannot perform this action on yourself"})
	}
	// Prevent targeting the room admin
	if identity == adminId {
		return c.Status(403).JSON(fiber.Map{"error": "Cannot ban the room admin"})
	}
	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomAdmin: true, Room: room.Name})
	var removeErr error
	_, removeErr = h.client.RemoveParticipant(ctx, &livekit.RoomParticipantIdentity{Room: room.Name, Identity: identity})
	if removeErr != nil {
		log.Error().Err(removeErr).Msg("LK RemoveParticipant failed (ban)")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to remove participant"})
	}
	h.sendSystemMessage(ctx, room.Name, "ban", claims.UserID, identity)
	if err := h.roomRepo.KickParticipant(room.ID, identity); err != nil {
		log.Warn().Err(err).Str("roomID", room.ID).Str("identity", identity).Msg("Failed to update ban in DB")
	}
	return c.JSON(fiber.Map{"status": "success"})
}

func containsAccess(accesses []string, target string) bool {
	for _, a := range accesses {
		if a == target {
			return true
		}
	}
	return false
}

// DisableParticipantVideo disables a participant's video.
// POST /api/room/:roomId/video/:identity/off
//
// @Summary Disable participant video
// @Description Disable a participant's video tracks. Moderator access required.
// @Tags rooms
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Param identity path string true "Participant identity"
// @Success 200 {object} map[string]string "{status: success}"
// @Failure 400 {object} ErrorResponse "Cannot target yourself"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 403 {object} ErrorResponse "Not authorized"
// @Failure 404 {object} ErrorResponse "Participant not found"
// @Failure 500 {object} ErrorResponse "Failed to disable video"
// @Router /room/{roomId}/video/{identity}/off [post]
func (h *RoomHandler) DisableParticipantVideo(c *fiber.Ctx) error {
	roomID, identity := c.Params("roomId"), c.Params("identity")
	claims := c.Locals("user").(*auth.Claims)
	room, adminId, err := h.resolveRoom(c, roomID)
	if err != nil {
		return nil
	}
	if !isRoomModerator(claims, adminId, room.ID, h.roomRepo) {
		return c.Status(403).JSON(fiber.Map{"error": "not authorized for this room"})
	}
	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomAdmin: true, Room: room.Name})
	p, err := h.client.GetParticipant(ctx, &livekit.RoomParticipantIdentity{Room: room.Name, Identity: identity})
	if err != nil {
		return c.Status(404).JSON(fiber.Map{"error": "Participant not found"})
	}
	for _, track := range p.Tracks {
		if track.Type == livekit.TrackType_VIDEO && track.Source == livekit.TrackSource_CAMERA {
			if _, err := h.client.MutePublishedTrack(ctx, &livekit.MuteRoomTrackRequest{
				Room: room.Name, Identity: identity, TrackSid: track.Sid, Muted: true,
			}); err != nil {
				log.Warn().Err(err).Str("room", room.Name).Str("identity", identity).Str("track", track.Sid).Msg("Failed to mute camera track")
			}
		}
	}
	return c.JSON(fiber.Map{"status": "success"})
}

// BringToStage brings a participant to the stage. Not yet implemented.
// POST /api/room/:roomId/stage/:identity/bring
//
// @Summary Bring to stage
// @Description Bring a participant to the stage. Not yet implemented.
// @Tags rooms
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Param identity path string true "Participant identity"
// @Success 501 {object} map[string]string "{error: not yet implemented}"
// @Router /room/{roomId}/stage/{identity}/bring [post]
func (h *RoomHandler) BringToStage(c *fiber.Ctx) error {
	return c.Status(fiber.StatusNotImplemented).JSON(fiber.Map{"error": "not yet implemented"})
}

// RemoveFromStage removes a participant from the stage. Not yet implemented.
// POST /api/room/:roomId/stage/:identity/remove
//
// @Summary Remove from stage
// @Description Remove a participant from the stage. Not yet implemented.
// @Tags rooms
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Param identity path string true "Participant identity"
// @Success 501 {object} map[string]string "{error: not yet implemented}"
// @Router /room/{roomId}/stage/{identity}/remove [post]
func (h *RoomHandler) RemoveFromStage(c *fiber.Ctx) error {
	return c.Status(fiber.StatusNotImplemented).JSON(fiber.Map{"error": "not yet implemented"})
}

// UpdateSettings updates room settings.
// PUT /api/room/:roomId/settings
//
// @Summary Update room settings
// @Description Update room settings (isPublic, maxParticipants, recordings, etc.). Room creator or superadmin only.
// @Tags rooms
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Param request body object true "Room settings to update"
// @Success 200 {object} map[string]interface{} "{message: settings updated}"
// @Failure 400 {object} ErrorResponse "Invalid body"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 403 {object} ErrorResponse "Not the room creator"
// @Failure 404 {object} ErrorResponse "Room not found"
// @Failure 500 {object} ErrorResponse "Failed to update settings"
// @Router /room/{roomId}/settings [put]
func (h *RoomHandler) UpdateSettings(c *fiber.Ctx) error {
	roomID := c.Params("roomId")
	claims := c.Locals("user").(*auth.Claims)

	var input struct {
		IsPublic        *bool                `json:"isPublic"`
		MaxParticipants *int                 `json:"maxParticipants"`
		Settings        *models.RoomSettings `json:"settings"`
	}
	if err := c.BodyParser(&input); err != nil {
		return c.Status(400).JSON(fiber.Map{"error": "Invalid body"})
	}

	room, err := h.roomRepo.GetRoom(roomID)
	if err != nil {
		log.Error().Err(err).Str("roomId", roomID).Msg("Failed to look up room")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to look up room"})
	}
	if room == nil {
		return c.Status(404).JSON(fiber.Map{"error": "Room not found"})
	}

	adminID := room.AdminID
	if adminID == "" {
		adminID = room.CreatedBy
	}
	if claims.UserID != adminID && !containsAccess(claims.Accesses, "superadmin") {
		return c.Status(403).JSON(fiber.Map{"error": "Insufficient permissions"})
	}

	if input.IsPublic != nil {
		room.IsPublic = *input.IsPublic
	}
	if input.MaxParticipants != nil {
		limit := h.maxParticipantsLimit()
		if *input.MaxParticipants < 0 || *input.MaxParticipants > limit {
			return c.Status(400).JSON(fiber.Map{"error": fmt.Sprintf("maxParticipants must be between 0 and %d", limit)})
		}
		room.MaxParticipants = *input.MaxParticipants
	}
	if input.Settings != nil {
		// Preserve admin-only field — persistence is only changeable via AdminUpdateRoom.
		input.Settings.IsPersistent = room.Settings.IsPersistent
		// Clients that predate welcome sounds leave the field out; keep the host's choice.
		if input.Settings.AllowWelcomeSounds == nil {
			input.Settings.AllowWelcomeSounds = room.Settings.AllowWelcomeSounds
		}
		room.Settings = *input.Settings
	}

	if err := h.roomRepo.UpdateRoom(room); err != nil {
		log.Error().Err(err).Str("roomId", roomID).Msg("Failed to update room settings")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to update room settings"})
	}

	// Sync MaxParticipants to LiveKit
	if input.MaxParticipants != nil {
		ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomAdmin: true, Room: room.Name})
		if _, err := h.client.CreateRoom(ctx, &livekit.CreateRoomRequest{
			Name: room.Name, MaxParticipants: uint32(*input.MaxParticipants),
		}); err != nil {
			log.Warn().Err(err).Msg("Failed to sync MaxParticipants to LiveKit")
		}
	}

	return c.JSON(room)
}

// AdminListRooms lists all rooms with filtering and pagination.
// GET /api/admin/rooms
//
// @Summary Admin list rooms
// @Description List all rooms with filters (search, status, visibility, occupancy, date range). Superadmin access required.
// @Tags admin
// @Accept json
// @Produce json
// @Param page query int false "Page number" default(1)
// @Param limit query int false "Items per page" default(50) maximum(100)
// @Param search query string false "Search by room name or ID"
// @Param status query string false "Comma-separated: active, suspended, archived"
// @Param visibility query string false "Comma-separated: public, private"
// @Param occupancy query string false "Filter by participant count: empty, 1-5, 6-20, 20+"
// @Param createdBy query string false "Filter by creator user ID"
// @Param owner query string false "Filter by owner name or email"
// @Param dateFrom query string false "Created on or after this date (YYYY-MM-DD)"
// @Param dateTo query string false "Created on or before this date, inclusive (YYYY-MM-DD)"
// @Param lastActivityFrom query string false "Last activity on or after this date (YYYY-MM-DD)"
// @Param lastActivityTo query string false "Last activity on or before this date, inclusive (YYYY-MM-DD)"
// @Param sort query string false "Sort field: name, createdAt, maxParticipants, participantsCount, lastActivityAt, createdBy" default(createdAt)
// @Param order query string false "Sort direction: asc, desc" default(desc)
// @Success 200 {object} map[string]interface{} "{rooms, total, page, limit}"
// @Failure 400 {object} ErrorResponse "Invalid filter"
// @Failure 401 {object} ErrorResponse "Unauthorized"
// @Failure 403 {object} ErrorResponse "Forbidden"
// @Failure 500 {object} ErrorResponse "Failed to list rooms"
// @Router /admin/rooms [get]
func (h *RoomHandler) AdminListRooms(c *fiber.Ctx) error {
	p := repository.RoomFilterParams{
		Page:   c.QueryInt("page", 1),
		Limit:  c.QueryInt("limit", 50),
		Search: c.Query("q"),
	}

	// Parse multi-value visibility
	if vis := c.Query("visibility"); vis != "" {
		p.Visibility = strings.Split(vis, ",")
		for _, v := range p.Visibility {
			if v != "public" && v != "private" {
				return c.Status(400).JSON(fiber.Map{"error": "Invalid visibility: " + v})
			}
		}
	}

	// Parse status
	if st := c.Query("status"); st != "" {
		p.Status = strings.Split(st, ",")
		validStatuses := map[string]bool{"active": true, "suspended": true, "archived": true}
		for _, v := range p.Status {
			if !validStatuses[v] {
				return c.Status(400).JSON(fiber.Map{"error": "Invalid status: " + v})
			}
		}
	}

	// Parse occupancy (filters on actual participant count)
	p.Occupancy = c.Query("occupancy")
	if p.Occupancy != "" {
		validOcc := map[string]bool{"empty": true, "1-5": true, "6-20": true, "20+": true}
		if !validOcc[p.Occupancy] {
			return c.Status(400).JSON(fiber.Map{"error": "Invalid occupancy filter"})
		}
	}

	// Parse capacity (legacy, on max_participants)
	if p.Occupancy == "" {
		p.Capacity = c.Query("capacity")
		if p.Capacity != "" {
			validCaps := map[string]bool{"empty": true, "1-5": true, "6-20": true, "20+": true}
			if !validCaps[p.Capacity] {
				return c.Status(400).JSON(fiber.Map{"error": "Invalid capacity filter"})
			}
		}
	}

	// Parse created
	p.Created = c.Query("created")
	if p.Created != "" {
		validDurations := map[string]bool{"today": true, "7d": true, "30d": true}
		if !validDurations[p.Created] {
			return c.Status(400).JSON(fiber.Map{"error": "Invalid created filter"})
		}
	}

	// Parse new filters
	p.Owner = c.Query("owner")

	// All four take a bare YYYY-MM-DD, the shape the other admin date filters
	// document and the admin UI sends. They used to be handed to the repository
	// unchecked, where an RFC3339 parse dropped whatever it could not read.
	dates, invalid := queryDayFilters(c, "dateFrom", "dateTo", "lastActivityFrom", "lastActivityTo")
	if invalid != "" {
		return c.Status(400).JSON(fiber.Map{"error": invalidDayFilter(invalid)})
	}
	p.DateFrom, p.DateTo, p.LastActivityFrom, p.LastActivityTo = dates[0], dates[1], dates[2], dates[3]

	// Parse sort/order
	p.Sort = c.Query("sort", "createdAt")
	p.Order = c.Query("order", orderDesc)
	validSorts := map[string]bool{
		"name": true, "createdAt": true, "maxParticipants": true,
		"participantsCount": true, "lastActivityAt": true, "createdBy": true,
	}
	if !validSorts[p.Sort] {
		return c.Status(400).JSON(fiber.Map{"error": "Invalid sort field"})
	}
	if p.Order != orderAsc && p.Order != orderDesc {
		return c.Status(400).JSON(fiber.Map{"error": "Invalid order, must be asc or desc"})
	}

	// Clamp limit
	if p.Limit <= 0 || p.Limit > 100 {
		p.Limit = 50
	}

	// Clamp page
	if p.Page <= 0 {
		p.Page = 1
	}

	rooms, total, err := h.roomRepo.GetAllRoomsFiltered(&p)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to fetch rooms"})
	}

	// Enrich with computed fields (participants count, owner names, last activity)
	enriched, err := h.roomRepo.EnrichAdminRoomDetails(rooms)
	if err != nil {
		// Non-fatal — log and return basic rooms
		return c.JSON(fiber.Map{"rooms": rooms, "total": total, "page": p.Page, "limit": p.Limit})
	}

	return c.JSON(fiber.Map{"rooms": enriched, "total": total, "page": p.Page, "limit": p.Limit})
}

// GetAdminStats returns aggregate system statistics for the admin dashboard KPI strip.
// GET /api/admin/stats
//
// @Summary Admin dashboard stats
// @Description Aggregate system statistics for admin dashboard KPI strip (total users, rooms, active now, etc.). Superadmin access required.
// @Tags admin
// @Accept json
// @Produce json
// @Success 200 {object} map[string]interface{} "Dashboard stats"
// @Failure 401 {object} ErrorResponse "Unauthorized"
// @Failure 403 {object} ErrorResponse "Forbidden"
// @Failure 500 {object} ErrorResponse "Failed"
// @Router /admin/stats [get]
func (h *RoomHandler) GetAdminStats(c *fiber.Ctx) error {
	now := time.Now()
	dayAgo := now.Add(-24 * time.Hour)
	weekAgo := now.Add(-7 * 24 * time.Hour)

	totalRooms, err := h.roomRepo.CountRooms()
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to count rooms"})
	}

	activeRooms, err := h.roomRepo.CountActiveRooms()
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to count active rooms"})
	}

	privateRooms, err := h.roomRepo.CountPrivateRooms()
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to count private rooms"})
	}

	publicRooms, err := h.roomRepo.CountPublicRooms()
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to count public rooms"})
	}

	emptyRooms, err := h.roomRepo.CountEmptyRooms()
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to count empty rooms"})
	}

	roomsLast24h, err := h.roomRepo.CountRoomsSince(dayAgo)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to count rooms since"})
	}

	roomsLast7d, err := h.roomRepo.CountRoomsSince(weekAgo)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to count rooms since"})
	}

	avgUsersPerRoom, err := h.roomRepo.AvgParticipantsPerRoom()
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to compute avg participants"})
	}

	onlineUsers, err := h.roomRepo.CountActiveParticipants()
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to count active participants"})
	}

	totalUsers, err := h.userRepo.CountUsers()
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to count users"})
	}

	staleRooms, err := h.roomRepo.CountStaleRooms(48)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to count stale rooms"})
	}

	return c.JSON(fiber.Map{
		"totalRooms":      totalRooms,
		"activeRooms":     activeRooms,
		"privateRooms":    privateRooms,
		"publicRooms":     publicRooms,
		"emptyRooms":      emptyRooms,
		"flaggedRooms":    0,
		"pendingActions":  0,
		"roomsLast24h":    roomsLast24h,
		"roomsLast7d":     roomsLast7d,
		"avgUsersPerRoom": avgUsersPerRoom,
		"onlineUsers":     onlineUsers,
		"totalUsers":      totalUsers,
		"staleRooms":      staleRooms,
		"moderationFlags": 0,
	})
}

// AdminGenerateToken generates a room token. Not yet implemented.
// POST /api/admin/rooms/:roomId/token
//
// @Summary Admin generate token (NYI)
// @Description Generate a LiveKit token for a room. Not yet implemented.
// @Tags admin
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Success 501 {object} map[string]string "{error: not yet implemented}"
// @Router /admin/rooms/{roomId}/token [post]
func (h *RoomHandler) AdminGenerateToken(c *fiber.Ctx) error {
	return c.Status(fiber.StatusNotImplemented).JSON(fiber.Map{"error": "not yet implemented"})
}

// @Summary Close room (admin)
// @Description Permanently delete a room by ID. Enqueues room deletion and returns immediately.
// @Tags admin
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Security BearerAuth
// @Success 202 {object} map[string]interface{} "Deletion queued"
// @Failure 400 {object} ErrorResponse "Room already inactive"
// @Failure 404 {object} ErrorResponse "Room not found"
// @Failure 500 {object} ErrorResponse "Internal server error"
// @Router /admin/rooms/{roomId} [delete]
func (h *RoomHandler) AdminCloseRoom(c *fiber.Ctx) error {
	roomID := c.Params("roomId")
	room, err := h.roomRepo.GetRoom(roomID)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to fetch room"})
	}
	if room == nil {
		return c.Status(404).JSON(fiber.Map{"error": "Room not found"})
	}

	payload := queue.RoomDeletePayload{
		RoomID:        roomID,
		SystemEvent:   "room_closed",
		SystemMessage: "This room has been closed by an administrator",
		Purge:         true, // admin close = full wipe
	}
	if err := queue.Enqueue(context.Background(), database.GetDB(), "room_delete", payload,
		queue.WithPriority(1), queue.WithMaxAttempts(3),
		queue.WithDedupeKey(roomDeleteDedupeKey(roomID, true))); err != nil {
		if errors.Is(err, queue.ErrDuplicateJob) {
			return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": "Deletion already in progress"})
		}
		log.Error().Err(err).Str("roomId", roomID).Msg("Failed to enqueue room deletion")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to queue deletion"})
	}

	return c.Status(fiber.StatusAccepted).JSON(fiber.Map{"message": "Room close queued"})
}

// @Summary Suspend room (admin)
// @Description Suspend a room, ending all active calls but preserving room data. Enqueues suspension and returns immediately.
// @Tags admin
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Security BearerAuth
// @Success 202 {object} map[string]interface{} "Suspension queued"
// @Failure 400 {object} ErrorResponse "Room already inactive"
// @Failure 404 {object} ErrorResponse "Room not found"
// @Failure 500 {object} ErrorResponse "Internal server error"
// @Router /admin/rooms/{roomId}/suspend [post]
func (h *RoomHandler) AdminSuspendRoom(c *fiber.Ctx) error {
	roomID := c.Params("roomId")
	room, err := h.roomRepo.GetRoom(roomID)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to fetch room"})
	}
	if room == nil {
		return c.Status(404).JSON(fiber.Map{"error": "Room not found"})
	}
	if !room.IsActive {
		return c.Status(400).JSON(fiber.Map{"error": "Room is not active"})
	}

	payload := queue.RoomSuspendPayload{
		RoomID: roomID,
	}
	if err := queue.Enqueue(context.Background(), database.GetDB(), "room_suspend", payload,
		queue.WithPriority(2), queue.WithMaxAttempts(3)); err != nil {
		log.Error().Err(err).Str("roomId", roomID).Msg("Failed to enqueue room suspension")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to queue suspension"})
	}

	return c.Status(fiber.StatusAccepted).JSON(fiber.Map{"message": "Room suspension queued"})
}

// AdminReactivateRoom reactivates a suspended room.
// POST /api/admin/rooms/:roomId/reactivate
//
// @Summary Reactivate room
// @Description Reactivate a suspended room. Superadmin access required.
// @Tags admin
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Success 200 {object} models.Room "Reactivated room"
// @Failure 400 {object} ErrorResponse "Room not suspended"
// @Failure 401 {object} ErrorResponse "Unauthorized"
// @Failure 403 {object} ErrorResponse "Forbidden"
// @Failure 404 {object} ErrorResponse "Room not found"
// @Failure 409 {object} ErrorResponse "Another active room holds the name"
// @Failure 500 {object} ErrorResponse "Failed to reactivate"
// @Router /admin/rooms/{roomId}/reactivate [post]
func (h *RoomHandler) AdminReactivateRoom(c *fiber.Ctx) error {
	roomID := c.Params("roomId")
	room, err := h.roomRepo.GetRoom(roomID)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to fetch room"})
	}
	if room == nil {
		return c.Status(404).JSON(fiber.Map{"error": "Room not found"})
	}
	if room.IsActive {
		return c.Status(400).JSON(fiber.Map{"error": "Room is already active"})
	}
	room.IsActive = true
	room.ExpiresAt = time.Now().Add(24 * time.Hour)
	if err := h.roomRepo.UpdateRoom(room); err != nil {
		if errors.Is(err, models.ErrRoomNameTaken) {
			return c.Status(409).JSON(fiber.Map{"error": err.Error()})
		}
		log.Error().Err(err).Str("roomId", roomID).Msg("Failed to reactivate room")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to reactivate room"})
	}
	// Also recreate the LiveKit room
	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomCreate: true})
	if _, err := h.client.CreateRoom(ctx, &livekit.CreateRoomRequest{
		Name: room.Name, MaxParticipants: uint32(room.MaxParticipants),
	}); err != nil {
		log.Warn().Err(err).Str("room", room.Name).Msg("Failed to recreate LiveKit room during reactivation")
	}
	return c.JSON(room)
}

// AdminUpdateRoom updates room properties from admin panel.
// PUT /api/admin/rooms/:roomId
//
// @Summary Admin update room
// @Description Update room name or settings. Superadmin access required.
// @Tags admin
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Param request body object true "Room update fields"
// @Success 200 {object} map[string]interface{} "{message: room updated}"
// @Failure 400 {object} ErrorResponse "Invalid request"
// @Failure 401 {object} ErrorResponse "Unauthorized"
// @Failure 403 {object} ErrorResponse "Forbidden"
// @Failure 404 {object} ErrorResponse "Room not found"
// @Failure 500 {object} ErrorResponse "Failed to update room"
// @Router /admin/rooms/{roomId} [put]
func (h *RoomHandler) AdminUpdateRoom(c *fiber.Ctx) error {
	roomID := c.Params("roomId")
	var input struct {
		MaxParticipants *int                          `json:"maxParticipants"`
		Settings        *AdminUpdateRoomSettingsInput `json:"settings"`
	}
	if err := c.BodyParser(&input); err != nil {
		return c.Status(400).JSON(fiber.Map{"error": "Invalid input"})
	}

	// Input validation
	limit := h.maxParticipantsLimit()
	if input.MaxParticipants != nil && (*input.MaxParticipants < 1 || *input.MaxParticipants > limit) {
		return c.Status(400).JSON(fiber.Map{"error": fmt.Sprintf("maxParticipants must be between 1 and %d", limit)})
	}

	room, err := h.roomRepo.GetRoom(roomID)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to fetch room"})
	}
	if room == nil {
		return c.Status(404).JSON(fiber.Map{"error": "Room not found"})
	}

	// Apply all changes in-memory, then single atomic write
	if input.Settings != nil {
		merged := room.Settings
		if input.Settings.AllowChat != nil {
			merged.AllowChat = *input.Settings.AllowChat
		}
		if input.Settings.AllowVideo != nil {
			merged.AllowVideo = *input.Settings.AllowVideo
		}
		if input.Settings.AllowAudio != nil {
			merged.AllowAudio = *input.Settings.AllowAudio
		}
		if input.Settings.RequireApproval != nil {
			merged.RequireApproval = *input.Settings.RequireApproval
		}
		if input.Settings.E2EE != nil {
			merged.E2EE = *input.Settings.E2EE
		}
		if input.Settings.IsPersistent != nil {
			merged.IsPersistent = *input.Settings.IsPersistent
		}
		if input.Settings.AllowWelcomeSounds != nil {
			merged.AllowWelcomeSounds = input.Settings.AllowWelcomeSounds
		}
		room.Settings = merged
	}
	if input.MaxParticipants != nil {
		room.MaxParticipants = *input.MaxParticipants
	}
	// Single atomic write — eliminates two-write race
	if input.Settings != nil || input.MaxParticipants != nil {
		if err := h.roomRepo.UpdateRoom(room); err != nil {
			return c.Status(500).JSON(fiber.Map{"error": "Failed to update room"})
		}
	}

	// Sync MaxParticipants to LiveKit
	if input.MaxParticipants != nil {
		ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomAdmin: true, Room: room.Name})
		if _, err := h.client.CreateRoom(ctx, &livekit.CreateRoomRequest{
			Name: room.Name, MaxParticipants: uint32(*input.MaxParticipants),
		}); err != nil {
			log.Warn().Err(err).Msg("Failed to sync MaxParticipants to LiveKit (admin)")
		}
	}

	updated, err := h.roomRepo.GetRoom(roomID)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to fetch updated room"})
	}
	return c.JSON(updated)
}

// GetOnlineCount returns total online participants and publishers across all rooms.
// GET /api/admin/online-count
//
// @Summary Get online count
// @Description Get total online participants and publishers across all active LiveKit rooms. Superadmin access required.
// @Tags admin
// @Accept json
// @Produce json
// @Success 200 {object} map[string]interface{} "{totalParticipants, totalPublishers, activeRooms, rooms}"
// @Failure 401 {object} ErrorResponse "Unauthorized"
// @Failure 403 {object} ErrorResponse "Forbidden"
// @Failure 500 {object} ErrorResponse "Failed"
// @Router /admin/online-count [get]
func (h *RoomHandler) GetOnlineCount(c *fiber.Ctx) error {
	count, err := h.roomRepo.CountActiveParticipants()
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to count participants"})
	}
	return c.JSON(fiber.Map{"count": count})
}

// AdminLiveKitStats returns aggregate stats from the LiveKit server.
// AdminLiveKitStats returns LiveKit server stats.
// GET /api/admin/livekit/stats
//
// @Summary LiveKit stats
// @Description Get LiveKit server statistics. Superadmin access required.
// @Tags admin
// @Accept json
// @Produce json
// @Success 200 {object} map[string]interface{} "{totalParticipants, totalPublishers, activeRooms, rooms}"
// @Failure 401 {object} ErrorResponse "Unauthorized"
// @Failure 403 {object} ErrorResponse "Forbidden"
// @Failure 500 {object} ErrorResponse "Failed"
// @Router /admin/livekit/stats [get]
func (h *RoomHandler) AdminLiveKitStats(c *fiber.Ctx) error {
	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomList: true})
	resp, err := h.client.ListRooms(ctx, &livekit.ListRoomsRequest{})
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to fetch LiveKit stats"})
	}

	type RoomStat struct {
		Name            string `json:"name"`
		NumParticipants uint32 `json:"numParticipants"`
		NumPublishers   uint32 `json:"numPublishers"`
		CreationTime    int64  `json:"creationTime"`
	}
	var totalParticipants, totalPublishers uint32
	rooms := make([]RoomStat, 0, len(resp.Rooms))
	for _, r := range resp.Rooms {
		totalParticipants += r.NumParticipants
		totalPublishers += r.NumPublishers
		rooms = append(rooms, RoomStat{
			Name:            r.Name,
			NumParticipants: r.NumParticipants,
			NumPublishers:   r.NumPublishers,
			CreationTime:    r.CreationTime,
		})
	}
	return c.JSON(fiber.Map{
		"totalParticipants": totalParticipants,
		"totalPublishers":   totalPublishers,
		"activeRooms":       len(resp.Rooms),
		"rooms":             rooms,
	})
}

// AdminGetRoomParticipants fetches live participant data from LiveKit for a specific room.
// GET /api/admin/rooms/:roomId/participants
//
// @Summary Get room participants
// @Description Get live participant data from LiveKit for a specific room. Superadmin access required.
// @Tags admin
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Success 200 {object} map[string]interface{} "{participants, room}"
// @Failure 401 {object} ErrorResponse "Unauthorized"
// @Failure 403 {object} ErrorResponse "Forbidden"
// @Failure 404 {object} ErrorResponse "Room not found"
// @Failure 500 {object} ErrorResponse "Failed"
// @Router /admin/rooms/{roomId}/participants [get]
func (h *RoomHandler) AdminGetRoomParticipants(c *fiber.Ctx) error {
	roomID := c.Params("roomId")
	room, err := h.roomRepo.GetRoom(roomID)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to fetch room"})
	}
	if room == nil {
		return c.Status(404).JSON(fiber.Map{"error": "Room not found"})
	}

	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomAdmin: true, Room: room.Name})
	resp, err := h.client.ListParticipants(ctx, &livekit.ListParticipantsRequest{Room: room.Name})
	if err != nil {
		// Room may not be active in LiveKit — return empty list
		return c.JSON(fiber.Map{"participants": []struct{}{}, "room": room})
	}

	type TrackStat struct {
		Sid     string `json:"sid"`
		Type    string `json:"type"`
		Source  string `json:"source"`
		Muted   bool   `json:"muted"`
		Bitrate uint32 `json:"bitrate"` // target bitrate from highest quality layer
	}
	type ParticipantStat struct {
		Sid         string      `json:"sid"`
		Identity    string      `json:"identity"`
		Name        string      `json:"name"`
		State       string      `json:"state"`
		JoinedAt    int64       `json:"joinedAt"`
		IsPublisher bool        `json:"isPublisher"`
		Tracks      []TrackStat `json:"tracks"`
	}

	participants := make([]ParticipantStat, 0, len(resp.Participants))
	for _, p := range resp.Participants {
		tracks := make([]TrackStat, 0, len(p.Tracks))
		for _, t := range p.Tracks {
			var bitrate uint32
			for _, layer := range t.Layers { //nolint:staticcheck // Layers is deprecated but VideoLayers field is not available in this version of the protocol SDK
				if layer.Bitrate > bitrate {
					bitrate = layer.Bitrate
				}
			}
			tracks = append(tracks, TrackStat{
				Sid:     t.Sid,
				Type:    t.Type.String(),
				Source:  t.Source.String(),
				Muted:   t.Muted,
				Bitrate: bitrate,
			})
		}
		participants = append(participants, ParticipantStat{
			Sid:         p.Sid,
			Identity:    p.Identity,
			Name:        p.Name,
			State:       p.State.String(),
			JoinedAt:    p.JoinedAt,
			IsPublisher: p.IsPublisher,
			Tracks:      tracks,
		})
	}
	return c.JSON(fiber.Map{"participants": participants, "room": room})
}

// UploadChatImage accepts a multipart image upload for in-room chat.
// Any authenticated participant may upload. The server selects the storage backend
// based on config (disk / inline base64 / s3) and returns the attachment metadata.
// POST /api/room/:roomId/chat/upload
//
// @Summary Upload chat image
// @Description Upload an image for in-room chat. Authenticated room participants only.
// @Tags rooms
// @Accept multipart/form-data
// @Produce json
// @Param roomId path string true "Room ID"
// @Param file formData file true "Image file to upload"
// @Success 200 {object} map[string]interface{} "{url, filename, size, ...}"
// @Failure 400 {object} ErrorResponse "Upload error"
// @Failure 401 {object} ErrorResponse "Not authenticated"
// @Failure 403 {object} ErrorResponse "Not a participant"
// @Failure 404 {object} ErrorResponse "Room not found"
// @Failure 413 {object} ErrorResponse "File too large"
// @Failure 500 {object} ErrorResponse "Failed to upload"
// @Router /room/{roomId}/chat/upload [post]
func (h *RoomHandler) UploadChatImage(c *fiber.Ctx) error {
	roomID := c.Params("roomId")
	claims := c.Locals("user").(*auth.Claims)

	// Verify the room exists.
	room, err := h.roomRepo.GetRoom(roomID)
	if err != nil || room == nil {
		return c.Status(404).JSON(fiber.Map{"error": "Room not found"})
	}

	// Check participant status
	isParticipant, err := h.roomRepo.IsParticipant(room.ID, claims.UserID)
	if err != nil {
		log.Error().Err(err).Msg("Failed to check participant status")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to verify access"})
	}
	if !isParticipant {
		return c.Status(403).JSON(fiber.Map{"error": "Not a participant in this room"})
	}

	// Check if chat is allowed
	if !room.Settings.AllowChat {
		return c.Status(403).JSON(fiber.Map{"error": "Chat is disabled for this room"})
	}

	// Enforce per-user upload quota and global disk threshold
	isSuperAdmin := false
	for _, a := range claims.Accesses {
		if a == string(models.AccessSuperAdmin) {
			isSuperAdmin = true
			break
		}
	}
	settings, err := h.settingsRepo.GetEffectiveSettings()
	if err != nil {
		log.Error().Err(err).Msg("Failed to get settings for upload quota check")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to verify upload quota"})
	}

	maxBytes := effectiveChatUploadMaxBytes(settings, h.uploadMax)
	maxDim := effectiveChatUploadMaxDimension(settings)

	file, err := c.FormFile("file")
	if err != nil {
		return c.Status(400).JSON(fiber.Map{"error": "Missing file field"})
	}
	if file.Size > maxBytes {
		return c.Status(413).JSON(fiber.Map{"error": "File too large"})
	}

	if !isSuperAdmin && settings.MaxUploadBytesPerUser > 0 {
		userBytes, err := h.uploadTracker.GetUserUploadBytes(claims.UserID)
		if err != nil {
			log.Error().Err(err).Msg("Failed to query user upload quota")
			return c.Status(500).JSON(fiber.Map{"error": "Failed to verify upload quota"})
		}
		if userBytes+file.Size > settings.MaxUploadBytesPerUser {
			return c.Status(507).JSON(fiber.Map{
				"error": fmt.Sprintf("Upload quota exceeded (max %d bytes per user)", settings.MaxUploadBytesPerUser),
			})
		}
	}

	if settings.GlobalDiskThresholdBytes > 0 {
		totalBytes, err := h.uploadTracker.GetTotalUploadBytes()
		if err != nil {
			log.Error().Err(err).Msg("Failed to query global upload threshold")
		} else if totalBytes+file.Size > settings.GlobalDiskThresholdBytes {
			return c.Status(507).JSON(fiber.Map{
				"error": "Server storage limit reached, please try again later",
			})
		}
	}

	f, err := file.Open()
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to read upload"})
	}
	defer f.Close()

	// Read into memory (limited to maxBytes, already checked above).
	data := make([]byte, file.Size)
	n, err := f.Read(data)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to read upload"})
	}
	data = data[:n]
	if int64(len(data)) > maxBytes {
		return c.Status(413).JSON(fiber.Map{"error": "File too large"})
	}

	// Validate image dimensions when decodable
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		if cfg.Width > maxDim || cfg.Height > maxDim {
			return c.Status(400).JSON(fiber.Map{"error": fmt.Sprintf("Image dimensions too large (max %dx%d)", maxDim, maxDim)})
		}
	}
	// If DecodeConfig fails, it's potentially not an image; let the storage backend decide

	// Always store sync so the client gets a usable {url,mime,...} attachment.
	// Async S3 queue returned 202 {status:upload_queued} with no url — FE can't send image.
	// asFile=1: allow generic file attachments (WebXDC sendToChat). Default remains image-only.
	asFile := c.FormValue("asFile") == "1" || c.FormValue("as_file") == "1"
	var attachment *storage.ChatAttachment
	var errStore error
	if asFile {
		attachment, errStore = h.uploadStore.StoreNamed(roomID, claims.UserID, data, file.Filename)
	} else {
		attachment, errStore = h.uploadStore.Store(roomID, claims.UserID, data)
	}
	if errStore != nil {
		log.Warn().Err(errStore).Str("roomId", roomID).Msg("Chat upload failed")
		return c.Status(400).JSON(fiber.Map{"error": errStore.Error()})
	}

	if h.uploadTracker != nil {
		hash, ext, backend := parseUploadMeta(attachment.URL, attachment.Mime, data)
		if attachment.StorageBackend != "" {
			backend = attachment.StorageBackend
		}
		if err := h.uploadTracker.Record(roomID, claims.UserID, hash, ext, attachment.Size, backend); err != nil {
			log.Warn().Err(err).Str("roomID", roomID).Str("hash", hash).Msg("failed to track chat upload")
		}
	}

	return c.JSON(attachment)
}

// AdminKickParticipant removes any participant from a room (no creator check).
// AdminKickParticipant kicks a participant from a room (admin).
// POST /api/admin/rooms/:roomId/participants/:identity/kick
//
// @Summary Admin kick participant
// @Description Kick a participant from a room. Superadmin access required.
// @Tags admin
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Param identity path string true "Participant identity"
// @Success 200 {object} map[string]string "{status: success}"
// @Failure 401 {object} ErrorResponse "Unauthorized"
// @Failure 403 {object} ErrorResponse "Forbidden"
// @Failure 404 {object} ErrorResponse "Room or participant not found"
// @Failure 500 {object} ErrorResponse "Failed"
// @Router /admin/rooms/{roomId}/participants/{identity}/kick [post]
func (h *RoomHandler) AdminKickParticipant(c *fiber.Ctx) error {
	roomID := c.Params("roomId")
	identity := c.Params("identity")
	claims := c.Locals("user").(*auth.Claims)
	room, _ := h.roomRepo.GetRoom(roomID)
	if room == nil {
		return c.Status(404).JSON(fiber.Map{"error": "Room not found"})
	}
	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomAdmin: true, Room: room.Name})
	_, err := h.client.RemoveParticipant(ctx, &livekit.RoomParticipantIdentity{Room: room.Name, Identity: identity})
	if err != nil {
		log.Error().Err(err).Msg("LK RemoveParticipant failed (admin kick)")
		return c.Status(500).JSON(fiber.Map{"error": "Failed to remove participant"})
	}
	h.sendSystemMessage(ctx, room.Name, "kick", claims.UserID, identity)
	_ = h.roomRepo.RemoveParticipant(room.ID, identity)
	return c.JSON(fiber.Map{"status": "success"})
}

// AdminMuteParticipant mutes all audio tracks for a participant.
// AdminMuteParticipant mutes a participant in a room (admin).
// POST /api/admin/rooms/:roomId/participants/:identity/mute
//
// @Summary Admin mute participant
// @Description Mute a participant in a room. Superadmin access required.
// @Tags admin
// @Accept json
// @Produce json
// @Param roomId path string true "Room ID"
// @Param identity path string true "Participant identity"
// @Success 200 {object} map[string]string "{status: success}"
// @Failure 401 {object} ErrorResponse "Unauthorized"
// @Failure 403 {object} ErrorResponse "Forbidden"
// @Failure 404 {object} ErrorResponse "Room or participant not found"
// @Failure 500 {object} ErrorResponse "Failed"
// @Router /admin/rooms/{roomId}/participants/{identity}/mute [post]
func (h *RoomHandler) AdminMuteParticipant(c *fiber.Ctx) error {
	roomID := c.Params("roomId")
	identity := c.Params("identity")
	room, _ := h.roomRepo.GetRoom(roomID)
	if room == nil {
		return c.Status(404).JSON(fiber.Map{"error": "Room not found"})
	}
	ctx := h.withAuth(c.Context(), &lkauth.VideoGrant{RoomAdmin: true, Room: room.Name})

	// Get participant to find their audio track SIDs
	p, err := h.client.GetParticipant(ctx, &livekit.RoomParticipantIdentity{Room: room.Name, Identity: identity})
	if err != nil {
		return c.Status(404).JSON(fiber.Map{"error": "Participant not found"})
	}
	for _, track := range p.Tracks {
		if track.Type == livekit.TrackType_AUDIO {
			if _, err := h.client.MutePublishedTrack(ctx, &livekit.MuteRoomTrackRequest{
				Room:     room.Name,
				Identity: identity,
				TrackSid: track.Sid,
				Muted:    true,
			}); err != nil {
				log.Warn().Err(err).Str("room", room.Name).Str("identity", identity).Str("track", track.Sid).Msg("Failed to mute audio track (admin)")
			}
		}
	}
	return c.JSON(fiber.Map{"status": "success"})
}

// ListRoomEvents returns paginated room events.
// @Summary List room events
// @Description Get a paginated list of room activity events (room created, user joined) (requires superadmin access)
// @Tags admin
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param page query int false "Page number" default(1)
// @Param limit query int false "Items per page" default(50)
// @Param q query string false "Search by room name or user name"
// @Param type query string false "Comma-separated event types: room_created,room_joined"
// @Param dateFrom query string false "Start date (YYYY-MM-DD)"
// @Param dateTo query string false "End date (YYYY-MM-DD)"
// @Param order query string false "Sort direction: asc, desc" default(desc)
// @Success 200 {object} map[string]interface{} "{events, total, page, limit}"
// @Failure 400 {object} ErrorResponse "Invalid parameters"
// @Failure 401 {object} ErrorResponse "Unauthorized"
// @Failure 403 {object} ErrorResponse "Forbidden"
// @Failure 500 {object} ErrorResponse "Internal server error"
// @Router /admin/rooms/events [get]
func (h *RoomHandler) ListRoomEvents(c *fiber.Ctx) error {
	p := repository.RoomEventsFilterParams{
		Page:   c.QueryInt("page", 1),
		Limit:  c.QueryInt("limit", 50),
		Search: c.Query("q"),
	}

	// Parse event types
	if types := c.Query("type"); types != "" {
		p.Types = strings.Split(types, ",")
		validTypes := map[string]bool{"room_created": true, "room_joined": true}
		for _, v := range p.Types {
			if !validTypes[v] {
				return c.Status(400).JSON(fiber.Map{"error": "Invalid event type: " + v})
			}
		}
	}

	// Date range — validate format
	dates, invalid := queryDayFilters(c, "dateFrom", "dateTo")
	if invalid != "" {
		return c.Status(400).JSON(fiber.Map{"error": invalidDayFilter(invalid)})
	}
	p.DateFrom, p.DateTo = dates[0], dates[1]

	// Order
	p.Order = c.Query("order", orderDesc)
	if p.Order != orderAsc && p.Order != orderDesc {
		return c.Status(400).JSON(fiber.Map{"error": "Invalid order, must be asc or desc"})
	}

	// Clamp limit
	if p.Limit <= 0 || p.Limit > 100 {
		p.Limit = 50
	}

	// Clamp page
	if p.Page <= 0 {
		p.Page = 1
	}

	events, total, err := h.roomRepo.GetRoomEventsFiltered(&p)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": "Failed to fetch room events"})
	}

	return c.JSON(fiber.Map{
		"events": events,
		"total":  total,
		"page":   p.Page,
		"limit":  p.Limit,
	})
}

// detectUploadBackend classifies a chat upload URL into a storage backend type.
// Used to populate ChatUpload.StorageBackend for cleanup routing.
func detectUploadBackend(url string) string {
	if strings.HasPrefix(url, "data:") {
		return uploadBackendInline
	}
	if strings.HasPrefix(url, "/uploads/chat/") {
		return uploadBackendDisk
	}
	return uploadBackendS3
}

// mimeExtension returns the file extension for an allowed image MIME type.
func mimeExtension(mime string) string {
	switch mime {
	case "image/png":
		return extPNG
	case "image/jpeg":
		return extJPG
	case "image/gif":
		return extGIF
	case "image/webp":
		return extWebP
	}
	return ""
}

// parseUploadMeta extracts the content hash, file extension, and storage backend
// from a chat upload result. For inline uploads, hash is computed from data
// since the URL doesn't contain a filename.
// BulkSuspendRooms enqueues suspension for multiple rooms.
// Reports per-ID errors: "room not found", "already suspended", or queue failures.
// @Summary Bulk suspend rooms
// @Tags admin
// @Accept json
// @Produce json
// @Param request body BulkIDsRequest true "Room IDs to suspend"
// @Success 202 {object} BulkResult
// @Router /admin/rooms/bulk/suspend [post]
func (h *RoomHandler) BulkSuspendRooms(c *fiber.Ctx) error {
	var req BulkIDsRequest
	if err := c.BodyParser(&req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
	}
	if len(req.IDs) == 0 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "No room IDs provided"})
	}
	if len(req.IDs) > 500 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Maximum 500 rooms per request"})
	}

	rooms, err := h.roomRepo.GetRoomsByIDs(req.IDs)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Failed to fetch rooms"})
	}

	roomByID := make(map[string]*models.Room, len(rooms))
	for i := range rooms {
		roomByID[rooms[i].ID] = &rooms[i]
	}

	results := make(map[string]BulkItemResult, len(req.IDs))
	processed := 0
	failed := 0

	for _, id := range req.IDs {
		r, found := roomByID[id]
		if !found {
			results[id] = BulkItemResult{Success: false, Error: "room not found"}
			failed++
			continue
		}
		if !r.IsActive {
			results[id] = BulkItemResult{Success: true, Name: r.Name}
			processed++
			continue
		}
		payload := queue.RoomSuspendPayload{RoomID: r.ID}
		if err := queue.Enqueue(context.Background(), database.GetDB(), "room_suspend", payload,
			queue.WithPriority(2), queue.WithMaxAttempts(3)); err != nil {
			results[id] = BulkItemResult{Success: false, Name: r.Name, Error: err.Error()}
			failed++
		} else {
			results[id] = BulkItemResult{Success: true, Name: r.Name}
			processed++
		}
	}

	return c.Status(fiber.StatusAccepted).JSON(BulkResult{
		Results:        results,
		TotalProcessed: processed,
		TotalFailed:    failed,
	})
}

// BulkCloseRooms enqueues deletion for multiple rooms.
// Reports per-ID errors: "room not found" or queue failures.
// @Summary Bulk close rooms
// @Tags admin
// @Accept json
// @Produce json
// @Param request body BulkIDsRequest true "Room IDs to close"
// @Success 202 {object} BulkResult
// @Router /admin/rooms/bulk/close [post]
func (h *RoomHandler) BulkCloseRooms(c *fiber.Ctx) error {
	var req BulkIDsRequest
	if err := c.BodyParser(&req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Invalid request"})
	}
	if len(req.IDs) == 0 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "No room IDs provided"})
	}
	if len(req.IDs) > 500 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "Maximum 500 rooms per request"})
	}

	rooms, err := h.roomRepo.GetRoomsByIDs(req.IDs)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "Failed to fetch rooms"})
	}

	roomByID := make(map[string]*models.Room, len(rooms))
	for i := range rooms {
		roomByID[rooms[i].ID] = &rooms[i]
	}

	results := make(map[string]BulkItemResult, len(req.IDs))
	processed := 0
	failed := 0

	for _, id := range req.IDs {
		r, found := roomByID[id]
		if !found {
			results[id] = BulkItemResult{Success: false, Error: "room not found"}
			failed++
			continue
		}
		payload := queue.RoomDeletePayload{
			RoomID:        r.ID,
			SystemEvent:   "room_ended",
			SystemMessage: "Room closed by administrator",
			Purge:         true, // admin bulk close = full wipe
		}
		if err := queue.Enqueue(context.Background(), database.GetDB(), "room_delete", payload,
			queue.WithPriority(1), queue.WithMaxAttempts(3),
			queue.WithDedupeKey(roomDeleteDedupeKey(r.ID, true))); err != nil {
			if errors.Is(err, queue.ErrDuplicateJob) {
				// A purge for this room is already queued, which is the end
				// state the request asked for — report it as done, not failed.
				results[id] = BulkItemResult{Success: true, Name: r.Name}
				processed++
				continue
			}
			results[id] = BulkItemResult{Success: false, Name: r.Name, Error: err.Error()}
			failed++
		} else {
			results[id] = BulkItemResult{Success: true, Name: r.Name}
			processed++
		}
	}

	return c.Status(fiber.StatusAccepted).JSON(BulkResult{
		Results:        results,
		TotalProcessed: processed,
		TotalFailed:    failed,
	})
}

func parseUploadMeta(url, mime string, data []byte) (hash, ext, backend string) {
	backend = detectUploadBackend(url)
	switch backend {
	case uploadBackendDisk:
		// /uploads/chat/{room}/{user}/{hash}.ext  or legacy flat /uploads/chat/{hash}.ext
		rel := strings.TrimPrefix(url, "/uploads/chat/")
		filename := rel
		if slash := strings.LastIndex(rel, "/"); slash >= 0 {
			filename = rel[slash+1:]
		}
		if dotIdx := strings.LastIndex(filename, "."); dotIdx > 0 {
			return filename[:dotIdx], filename[dotIdx:], backend
		}
		return filename, "", backend
	case uploadBackendS3:
		// Scoped proxy URL or absolute S3 URL; last path segment is hash.ext
		if !strings.Contains(url, "/") {
			return "", "", backend
		}
		rel := url
		if strings.HasPrefix(url, "/uploads/chat/") {
			rel = strings.TrimPrefix(url, "/uploads/chat/")
		}
		filename := rel
		if slash := strings.LastIndex(rel, "/"); slash >= 0 {
			filename = rel[slash+1:]
		}
		if dotIdx := strings.LastIndex(filename, "."); dotIdx > 0 {
			return filename[:dotIdx], filename[dotIdx:], backend
		}
		return filename, "", backend
	default: // inline
		if len(data) > 0 {
			h := sha256.Sum256(data)
			return hex.EncodeToString(h[:]), mimeExtension(mime), backend
		}
		return "", mimeExtension(mime), backend
	}
}

// dispatchRoomEvent enqueues a webhook dispatch for room lifecycle events.
// Active webhooks subscribed to the event are fetched, and for each one,
// a dispatch_webhook job is enqueued with the room data and webhook secret.
func (h *RoomHandler) dispatchRoomEvent(ctx context.Context, event, roomID, roomName, userID string) {
	if h.webhookRepo == nil {
		return
	}

	webhooks, err := h.webhookRepo.ListActive(event)
	if err != nil {
		log.Warn().Err(err).Str("event", event).Msg("Failed to list active webhooks for event")
		return
	}
	if len(webhooks) == 0 {
		return
	}

	body := map[string]any{
		"roomId":   roomID,
		"roomName": roomName,
		"userId":   userID,
	}

	for i := range webhooks {
		wh := &webhooks[i]
		payload := queue.WebhookPayload{
			URL:    wh.URL,
			Event:  event,
			Body:   body,
			Secret: wh.Secret,
		}
		if err := queue.Enqueue(ctx, database.GetDB(), "dispatch_webhook", payload); err != nil {
			log.Warn().Err(err).Str("url", wh.URL).Str("event", event).
				Msg("Failed to enqueue webhook dispatch")
		}
	}
}
