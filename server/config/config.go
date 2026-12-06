package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Server   ServerConfig   `yaml:"server"`
	Database DatabaseConfig `yaml:"database"`
	LiveKit  LiveKitConfig  `yaml:"livekit"`
	Auth     AuthConfig     `yaml:"auth"`
	Logger   LoggerConfig   `yaml:"logger"`
	Cors     CorsConfig     `yaml:"cors"`
	Chat     ChatConfig     `yaml:"chat"`
	// TODO oncoming feature
	Recording RecordingConfig `yaml:"recording"`
	RateLimit RateLimitConfig `yaml:"rateLimit"`
	Queue     QueueConfig     `yaml:"queue"`
	Email     EmailConfig     `yaml:"email"`
	// Webxdc is experimental mini-apps in meetings (opt-in; requires domain).
	Webxdc WebxdcConfig `yaml:"webxdc"`
	// WelcomeSound holds the default limits for profile welcome sounds.
	WelcomeSound WelcomeSoundConfig `yaml:"welcomeSound"`
}

// Built-in welcome sound limits, used when neither config.yaml nor the admin panel sets one.
const (
	DefaultWelcomeSoundMaxBytes           = 32 * 1024
	DefaultWelcomeSoundMaxDurationSeconds = 7
	DefaultWelcomeSoundMaxPeakDbfs        = -1.0
	DefaultWelcomeSoundMaxLoudnessLufs    = -20.0
)

// WelcomeSoundConfig sets default upload limits for profile welcome sounds.
// The feature switch itself lives in the admin panel (off by default).
// A zero value means "use the built-in default".
type WelcomeSoundConfig struct {
	// MaxBytes is the largest accepted upload. Env: WELCOME_SOUND_MAX_BYTES
	MaxBytes int `yaml:"maxBytes" env:"WELCOME_SOUND_MAX_BYTES"`
	// MaxDurationSeconds is the longest accepted clip. Env: WELCOME_SOUND_MAX_DURATION_SECONDS
	MaxDurationSeconds int `yaml:"maxDurationSeconds" env:"WELCOME_SOUND_MAX_DURATION_SECONDS"`
	// MaxPeakDbfs rejects clips whose sample peak reaches this level. Env: WELCOME_SOUND_MAX_PEAK_DBFS
	MaxPeakDbfs float64 `yaml:"maxPeakDbfs" env:"WELCOME_SOUND_MAX_PEAK_DBFS"`
	// MaxLoudnessLufs rejects clips whose integrated loudness is above this level. Env: WELCOME_SOUND_MAX_LOUDNESS_LUFS
	MaxLoudnessLufs float64 `yaml:"maxLoudnessLufs" env:"WELCOME_SOUND_MAX_LOUDNESS_LUFS"`
}

// WebxdcConfig controls experimental WebXDC mini-apps (default off).
// Production: subdomain hosts webxdc-<id>.{baseDomain} + wildcard DNS/TLS.
// Local make dev: set baseDomain to localhost and/or devPathMode: true so
// packages serve at {publicBaseURL}/__webxdc/{id}/ (no wildcard DNS needed).
type WebxdcConfig struct {
	Enabled      bool   `yaml:"enabled" env:"WEBXDC_ENABLED"`
	BaseDomain   string `yaml:"baseDomain" env:"WEBXDC_BASE_DOMAIN"`
	UploadPolicy string `yaml:"uploadPolicy" env:"WEBXDC_UPLOAD_POLICY"` // owner_mod | any_member
	// StorageDir holds package .xdc files on disk (default ./data/webxdc).
	StorageDir string `yaml:"storageDir"`
	// TicketTTLMinutes is capability ticket lifetime (default 10).
	TicketTTLMinutes int `yaml:"ticketTTLMinutes"`
	// DevPathMode serves assets under /__webxdc/{instanceId}/ on the API host
	// instead of subdomains. Prefer false + baseDomain localhost for make dev
	// (browsers resolve webxdc-*.localhost → 127.0.0.1). Env: WEBXDC_DEV_PATH_MODE
	DevPathMode bool `yaml:"devPathMode" env:"WEBXDC_DEV_PATH_MODE"`
	// PublicBaseURL is the absolute API origin for path-mode iframe URLs,
	// e.g. http://localhost:7071. Env: WEBXDC_PUBLIC_BASE_URL
	PublicBaseURL string `yaml:"publicBaseURL" env:"WEBXDC_PUBLIC_BASE_URL"`
	// PublicPort is appended to subdomain iframe hosts when not 80/443
	// (local: 7071 → http://webxdc-id.localhost:7071). Env: WEBXDC_PUBLIC_PORT
	// Default: server.port when baseDomain is localhost.
	PublicPort string `yaml:"publicPort" env:"WEBXDC_PUBLIC_PORT"`
	// Limits
	MaxArchiveBytes      int64 `yaml:"maxArchiveBytes"`
	MaxUncompressedTotal int64 `yaml:"maxUncompressedTotal"`
	MaxEntries           int   `yaml:"maxEntries"`
	MaxSingleFileBytes   int64 `yaml:"maxSingleFileBytes"`
	StatusLogMaxUpdates  int   `yaml:"statusLogMaxUpdates"`
	SendUpdateMaxSize    int   `yaml:"sendUpdateMaxSize"`
	SendUpdateIntervalMs int   `yaml:"sendUpdateIntervalMs"`
	// Gallery is optional; default off.
	Gallery WebxdcGalleryConfig `yaml:"gallery"`
}

type WebxdcGalleryConfig struct {
	Enabled bool   `yaml:"enabled" env:"WEBXDC_GALLERY_ENABLED"`
	Source  string `yaml:"source"` // local | remote | both
	// RemoteCatalogURL is the catalog JSON/base URL (also admin-overridable in SystemSettings).
	RemoteCatalogURL    string `yaml:"remoteCatalogURL" env:"WEBXDC_GALLERY_REMOTE_URL"`
	AllowRemoteDownload bool   `yaml:"allowRemoteDownload"`
}

type ServerConfig struct {
	Port         string    `yaml:"port"`
	HTTPPort     string    `yaml:"httpPort"`
	Host         string    `yaml:"host"`
	ReadTimeout  ConfigInt `yaml:"readTimeout"`
	WriteTimeout ConfigInt `yaml:"writeTimeout"`
	EnableTLS    bool      `yaml:"enableTLS" env:"SERVER_ENABLE_TLS"`
	DisableTLS   bool      `yaml:"disableTLS"`
	CertFile     string    `yaml:"certFile" env:"SERVER_CERT_FILE"`
	KeyFile      string    `yaml:"keyFile" env:"SERVER_KEY_FILE"`
	Domain       string    `yaml:"domain" env:"SERVER_DOMAIN"`
	Email        string    `yaml:"email" env:"SERVER_EMAIL"`
	UseACME      bool      `yaml:"useACME" env:"SERVER_USE_ACME"`
	// ACME configures Let's Encrypt challenges. When empty/default, HTTP-01 is used.
	// Set challenge to "dns-01" with dnsProvider "cloudflare" for free wildcards
	// (*.domain) required by WebXDC subdomain hosts.
	ACME           ACMEConfig `yaml:"acme"`
	TrustedProxies []string   `yaml:"trustedProxies"`
	ProxyHeader    string     `yaml:"proxyHeader"`
	// BehindProxy enables trusted-proxy mode. Set to true when running
	// behind Cloudflare, nginx, or any reverse proxy that terminates TLS.
	BehindProxy bool `yaml:"behindProxy"`
	// CertAlgorithm selects the key algorithm for self-signed certificate generation.
	// Supported: "ed25519" (default), "ecdsa256", "rsa2048", or "rsa4096".
	// Renewal auto-detects and preserves the existing cert's algorithm.
	// Env: SERVER_CERT_ALGORITHM
	CertAlgorithm string `yaml:"certAlgorithm" env:"SERVER_CERT_ALGORITHM"`
	// MaxParticipantsLimit is the hard ceiling for room maxParticipants.
	// 0 means use internal default (1000).
	// Env: SERVER_MAX_PARTICIPANTS_LIMIT
	MaxParticipantsLimit int `yaml:"maxParticipantsLimit" env:"SERVER_MAX_PARTICIPANTS_LIMIT"`
	// MaxRoomsPerUser caps the number of active rooms a single user can create.
	// 0 means unlimited. Default when used as fallback: 100.
	// Env: SERVER_MAX_ROOMS_PER_USER
	MaxRoomsPerUser int `yaml:"maxRoomsPerUser" env:"SERVER_MAX_ROOMS_PER_USER"`
}

// ACMEConfig controls certificate issuance when server.useACME is true.
type ACMEConfig struct {
	// Challenge is "http-01" (default) or "dns-01".
	// Env: SERVER_ACME_CHALLENGE
	Challenge string `yaml:"challenge" env:"SERVER_ACME_CHALLENGE"`
	// DNSProvider is required for dns-01. Currently: "cloudflare".
	// Env: SERVER_ACME_DNS_PROVIDER
	DNSProvider string `yaml:"dnsProvider" env:"SERVER_ACME_DNS_PROVIDER"`
	// CloudflareAPIToken needs Zone → DNS → Edit (and Zone → Zone → Read for zone lookup).
	// Env: CLOUDFLARE_API_TOKEN or CF_API_TOKEN
	CloudflareAPIToken string `yaml:"cloudflareAPIToken" env:"CLOUDFLARE_API_TOKEN"`
}

// UseDNS01 reports whether ACME should use DNS-01 (wildcard-capable).
func (a ACMEConfig) UseDNS01() bool {
	c := strings.ToLower(strings.TrimSpace(a.Challenge))
	return c == "dns-01" || c == "dns01" || c == "dns"
}

// CloudflareToken returns the API token from config or env.
func (a ACMEConfig) CloudflareToken() string {
	if t := strings.TrimSpace(a.CloudflareAPIToken); t != "" {
		return t
	}
	if t := strings.TrimSpace(os.Getenv("CLOUDFLARE_API_TOKEN")); t != "" {
		return t
	}
	return strings.TrimSpace(os.Getenv("CF_API_TOKEN"))
}

// TLS mode constants for ServerConfig.TLSMode.
const (
	TLSModeNone   = "none"
	TLSModeManual = "manual" // certFile + keyFile (or install defaults)
	TLSModeACME   = "acme"   // Let's Encrypt HTTP-01 or DNS-01
)

// Default install paths used when enableTLS is on and cert paths are empty.
const (
	DefaultCertFile = "/etc/bedrud/cert.pem"
	DefaultKeyFile  = "/etc/bedrud/key.pem"
)

// HasExplicitCertFiles reports whether the operator set certFile and/or keyFile.
// Any non-empty path is treated as intent to use file-based TLS; missing half
// of the pair is filled by ResolveCertPaths defaults. Explicit paths always
// take precedence over ACME (see TLSMode).
func (s ServerConfig) HasExplicitCertFiles() bool {
	return strings.TrimSpace(s.CertFile) != "" || strings.TrimSpace(s.KeyFile) != ""
}

// ResolveCertPaths returns cert/key paths for manual TLS, applying install defaults
// when paths are empty. Operator-set paths are never replaced.
func (s ServerConfig) ResolveCertPaths() (certFile, keyFile string) {
	certFile = strings.TrimSpace(s.CertFile)
	keyFile = strings.TrimSpace(s.KeyFile)
	if certFile == "" {
		certFile = DefaultCertFile
	}
	if keyFile == "" {
		keyFile = DefaultKeyFile
	}
	return certFile, keyFile
}

// ResolveHTTPPort returns the HTTP-side listen port used when TLS is enabled:
// manual TLS dual-listen, ACME HTTP-01 challenge, and ACME DNS-01 redirect.
// Empty → "80". SERVER_HTTP_PORT is applied in Load before this is called.
func (s ServerConfig) ResolveHTTPPort() string {
	if p := strings.TrimSpace(s.HTTPPort); p != "" {
		return p
	}
	return "80"
}

// ResolveACMEHTTPSPort returns the HTTPS listen port for ACME and manual TLS.
// Empty server.port → "443". Explicit port always wins.
func (s ServerConfig) ResolveACMEHTTPSPort() string {
	if p := strings.TrimSpace(s.Port); p != "" {
		return p
	}
	return "443"
}

// ListenAddr builds host:port for TCP listeners.
// Empty host, 0.0.0.0, or :: bind all interfaces as ":port" so the kernel can
// dual-stack (IPv4+IPv6). Explicit hostnames/IPs are left unchanged.
func (s ServerConfig) ListenAddr(port string) string {
	host := strings.TrimSpace(s.Host)
	switch host {
	case "", "0.0.0.0", "::":
		return ":" + port
	default:
		return host + ":" + port
	}
}

// TLSMode selects how HTTPS is served.
//
// Precedence (highest first):
//  1. none     — TLS disabled
//  2. manual   — certFile and/or keyFile set (wins even if useACME is true)
//  3. acme     — useACME + domain, no cert paths in config
//  4. manual   — enableTLS with default /etc/bedrud/{cert,key}.pem paths
//
// Setting certFile/keyFile always selects file-based TLS. Leave both empty when
// using Let's Encrypt so ACME is not overridden by install placeholders.
func (s ServerConfig) TLSMode() string {
	if !s.EnableTLS || s.DisableTLS {
		return TLSModeNone
	}
	// Operator-supplied cert paths always win over ACME.
	if s.HasExplicitCertFiles() {
		return TLSModeManual
	}
	if s.UseACME && strings.TrimSpace(s.Domain) != "" {
		return TLSModeACME
	}
	// Self-signed / default path install without ACME
	return TLSModeManual
}

type DatabaseConfig struct {
	Host         string `yaml:"host"`
	Port         string `yaml:"port"`
	User         string `yaml:"user"`
	Password     string `yaml:"password"`
	DBName       string `yaml:"dbname"`
	SSLMode      string `yaml:"sslmode"`
	MaxIdleConns int    `yaml:"maxIdleConns"`
	MaxOpenConns int    `yaml:"maxOpenConns"`
	MaxLifetime  int    `yaml:"maxLifetime"` // in minutes
	Type         string `yaml:"type"`        // e.g., "postgres", "sqlite"
	Path         string `yaml:"path"`        // Path for SQLite, if used
}

type LiveKitConfig struct {
	Host string `yaml:"host"`
	// HostLocal is the browser signaling URL when the app is opened on localhost
	// (e.g. ws://localhost:7070/livekit via the Vite /livekit proxy in remote debug).
	HostLocal    string `yaml:"hostLocal"`
	InternalHost string `yaml:"internalHost"`
	APIKey       string `yaml:"apiKey"`
	APISecret    string `yaml:"apiSecret"`
	ConfigPath   string `yaml:"configPath"`
	// SkipTLSVerify skips TLS verification for the LiveKit API client (self-signed certs).
	// Env: LIVEKIT_SKIP_TLS_VERIFY
	SkipTLSVerify bool `yaml:"skipTLSVerify" env:"LIVEKIT_SKIP_TLS_VERIFY"`
	// External skips the embedded LiveKit server and /livekit proxy.
	// Set to true when using a separate LiveKit deployment (e.g. lk.bedrud.org).
	// Env: LIVEKIT_EXTERNAL
	External bool `yaml:"external" env:"LIVEKIT_EXTERNAL"`
	// NodeIP is the explicit IP address for embedded LiveKit's RTC node_ip.
	// When set, LiveKit uses this IP directly (use_external_ip=false) instead of
	// STUN-based detection. Required for air-gapped, Docker, or firewalled environments.
	// Env: LIVEKIT_NODE_IP
	NodeIP string `yaml:"nodeIP"`
}

// DefaultTokenDurationHours is the access token lifetime used when
// auth.tokenDuration is missing or not positive.
const DefaultTokenDurationHours = 24

type AuthConfig struct {
	JWTSecret           string       `yaml:"jwtSecret"`
	TokenDuration       ConfigInt    `yaml:"tokenDuration"` // in hours, default 24
	Google              OAuth2Config `yaml:"google"`
	Github              OAuth2Config `yaml:"github"`
	Twitter             OAuth2Config `yaml:"twitter"`
	FrontendURL         string       `yaml:"frontendURL"`
	SessionSecret       string       `yaml:"sessionSecret"`
	PasskeyChallengeTTL int          `yaml:"passkeyChallengeTTL"` // minutes, default 5. Env: AUTH_PASSKEY_CHALLENGE_TTL
	// RequireEmailVerification gates all local registration + login behind email verification.
	// When true, users must verify their email before they can access the app.
	// Default: false (backward compatible). Env: AUTH_REQUIRE_EMAIL_VERIFICATION
	RequireEmailVerification bool `yaml:"requireEmailVerification" env:"AUTH_REQUIRE_EMAIL_VERIFICATION"`
	// VerificationEmailCooldownMins is the minimum time between verification email resends.
	// Default: 2 minutes. Env: AUTH_VERIFICATION_COOLDOWN_MINS
	VerificationEmailCooldownMins int `yaml:"verificationEmailCooldownMins" env:"AUTH_VERIFICATION_COOLDOWN_MINS"`
	// VerificationTokenTTLHours controls how long verification links remain valid.
	// Default: 24 hours. Env: AUTH_VERIFICATION_TOKEN_TTL_HOURS
	VerificationTokenTTLHours int `yaml:"verificationTokenTTLHours" env:"AUTH_VERIFICATION_TOKEN_TTL_HOURS"`
	// UnverifiedAccountTTLHours controls automatic deletion of local/passkey accounts
	// that registered but never verified their email. 0 = disabled. Default: 48 hours.
	// Env: AUTH_UNVERIFIED_ACCOUNT_TTL_HOURS
	UnverifiedAccountTTLHours int `yaml:"unverifiedAccountTTLHours" env:"AUTH_UNVERIFIED_ACCOUNT_TTL_HOURS"`
	// ResetTokenTTLHours controls how long password reset links remain valid.
	// 0 means use default (1 hour). Env: AUTH_RESET_TOKEN_TTL_HOURS
	ResetTokenTTLHours int `yaml:"resetTokenTTLHours" env:"AUTH_RESET_TOKEN_TTL_HOURS"`
}

type OAuth2Config struct {
	ClientID     string `yaml:"clientId"`
	ClientSecret string `yaml:"clientSecret"`
	RedirectURL  string `yaml:"redirectUrl"`
}

type LoggerConfig struct {
	Level      string `yaml:"level"`
	OutputPath string `yaml:"outputPath"`
}

type CorsConfig struct {
	AllowedOrigins   string    `yaml:"allowedOrigins"`
	AllowedHeaders   string    `yaml:"allowedHeaders"`
	AllowedMethods   string    `yaml:"allowedMethods"`
	AllowCredentials bool      `yaml:"allowCredentials"`
	ExposeHeaders    string    `yaml:"exposeHeaders"`
	MaxAge           ConfigInt `yaml:"maxAge"`
}

// ChatConfig holds settings for in-room chat, including image upload storage and quotas.
type ChatConfig struct {
	Uploads ChatUploadConfig `yaml:"uploads"`
	// MaxUploadBytesPerUser caps total bytes a user can store via chat uploads.
	// 0 means unlimited. Default when used as fallback: 524288000 (500 MB).
	// Env: CHAT_MAX_UPLOAD_BYTES_PER_USER
	MaxUploadBytesPerUser int64 `yaml:"maxUploadBytesPerUser" env:"CHAT_MAX_UPLOAD_BYTES_PER_USER"`
	// GlobalDiskThresholdBytes is the total upload storage ceiling across all users.
	// When exceeded, all uploads are rejected until an admin frees space.
	// 0 means unlimited. Env: CHAT_GLOBAL_DISK_THRESHOLD_BYTES
	GlobalDiskThresholdBytes int64 `yaml:"globalDiskThresholdBytes" env:"CHAT_GLOBAL_DISK_THRESHOLD_BYTES"`
	// MaxMessageCount caps the number of chat messages kept per room.
	// 0 means unlimited. Default: 10000. Env: CHAT_MAX_MESSAGE_COUNT
	MaxMessageCount int `yaml:"maxMessageCount" env:"CHAT_MAX_MESSAGE_COUNT"`
	// MessageTTLHours is the max age of a chat message in hours.
	// Messages older than this are purged. 0 means forever. Default: 2160 (90 days).
	// Env: CHAT_MESSAGE_TTL_HOURS
	MessageTTLHours int `yaml:"messageTTLHours" env:"CHAT_MESSAGE_TTL_HOURS"`
}

// ChatUploadConfig controls where and how chat image uploads are stored.
// Backend choices: "disk" (default) stores files under DiskDir;
// "s3" uploads to an S3-compatible bucket (requires S3 fields);
// "inline" always returns base64 data URLs regardless of InlineMaxBytes.
type ChatUploadConfig struct {
	// Backend is "disk" (default), "s3", or "inline".
	Backend string `yaml:"backend"`
	// MaxBytes is the hard upload size limit (default 10 MB).
	MaxBytes ConfigInt `yaml:"maxBytes"`
	// MaxDimension is the max image width/height in pixels (default 8192).
	// 0 = use default. Overridable via admin settings chatUploadMaxDimension.
	MaxDimension ConfigInt `yaml:"maxDimension"`
	// InlineMaxBytes: images smaller than this are returned as data: URIs instead
	// of stored on disk / S3. Set to 0 to disable inline encoding. Default 512000 (500 KB).
	InlineMaxBytes ConfigInt `yaml:"inlineMaxBytes"`
	// DiskDir is the directory for disk-backend uploads. Default: ./data/uploads/chat
	DiskDir string `yaml:"diskDir"`
	// S3 holds connection info for the S3-compatible storage backend.
	S3 ChatUploadS3Config `yaml:"s3"`
}

type ChatUploadS3Config struct {
	Endpoint      string `yaml:"endpoint"`
	Bucket        string `yaml:"bucket"`
	Region        string `yaml:"region"`
	AccessKey     string `yaml:"accessKey"`
	SecretKey     string `yaml:"secretKey"`
	PublicBaseURL string `yaml:"publicBaseUrl"`
}

// TODO oncoming feature
// RecordingConfig controls recording storage.
type RecordingConfig struct {
	// MaxFileSizeMB caps each recording file. 0 = unlimited. Default 2048.
	MaxFileSizeMB int `yaml:"maxFileSizeMB"`
	// StorageDir is the directory for disk-backed recordings. Default: ./data/recordings
	StorageDir string `yaml:"storageDir"`
	// MaxRecordingsPerRoom caps total recordings per room. 0 = unlimited.
	// Applied to non-persistent rooms to prevent recording spam.
	MaxRecordingsPerRoom int `yaml:"maxRecordingsPerRoom"`
	// RetentionHours controls how long completed recordings are kept after room archive.
	// 0 = keep forever. Default: 720 (30 days). Env: RECORDING_RETENTION_HOURS
	RetentionHours int `yaml:"retentionHours" env:"RECORDING_RETENTION_HOURS"`
	// CleanupIntervalHours controls how often the scheduler checks for expired recordings.
	// 0 = disabled. Default: 24 (daily). Env: RECORDING_CLEANUP_INTERVAL_HOURS
	CleanupIntervalHours int `yaml:"cleanupIntervalHours" env:"RECORDING_CLEANUP_INTERVAL_HOURS"`
}

// QueueConfig controls the internal job queue worker.
type QueueConfig struct {
	PollInterval ConfigInt `yaml:"pollInterval"` // ms between polls, default 500. Env: QUEUE_POLL_INTERVAL
	MaxAttempts  int       `yaml:"maxAttempts"`  // max retries before failed, default 3. Env: QUEUE_MAX_ATTEMPTS
	Concurrency  int       `yaml:"concurrency"`  // worker goroutines, default 1. Env: QUEUE_CONCURRENCY
}

// EmailConfig controls SMTP settings and email template configuration.
type EmailConfig struct {
	SMTPHost      string              `yaml:"smtpHost"`      // Env: EMAIL_SMTP_HOST
	SMTPPort      int                 `yaml:"smtpPort"`      // Env: EMAIL_SMTP_PORT
	Username      string              `yaml:"username"`      // Env: EMAIL_USERNAME
	Password      string              `yaml:"password"`      // Env: EMAIL_PASSWORD
	FromAddress   string              `yaml:"fromAddress"`   // Env: EMAIL_FROM_ADDRESS
	FromName      string              `yaml:"fromName"`      // Env: EMAIL_FROM_NAME
	TLSSkipVerify bool                `yaml:"tlsSkipVerify"` // Skip TLS cert validation. Env: EMAIL_TLS_SKIP_VERIFY
	SMTPSMode     bool                `yaml:"smtpsMode"`     // Direct TLS (SMTPS, port 465). Env: EMAIL_SMTPS_MODE
	Templates     EmailTemplateConfig `yaml:"templates"`     // Email branding and per-template overrides
}

// EmailTemplateConfig controls email branding and per-template text overrides.
// Values can be overridden per-instance via the admin panel SystemSettings.
type EmailTemplateConfig struct {
	InstanceName  string            `yaml:"instanceName"` // Default "Bedrud"
	SupportEmail  string            `yaml:"supportEmail"`
	InstanceURL   string            `yaml:"instanceUrl"`
	HeaderBgColor string            `yaml:"headerBgColor"` // Hex color, default "#1a1a2e"
	ButtonBgColor string            `yaml:"buttonBgColor"` // Hex color, default "#e11d48"
	SubjectLines  map[string]string `yaml:"subjectLines"`  // Per-template subject override
	PreheaderText map[string]string `yaml:"preheaderText"` // Per-template preheader text
}

// RateLimitConfig controls rate limiting for auth and guest endpoints.
// Nil fields = use defaults. Set to 0 to disable.
type RateLimitConfig struct {
	AuthMaxRequests       *int `yaml:"authMaxRequests"`
	AuthWindowSecs        *int `yaml:"authWindowSecs"`
	AuthResendMaxRequests *int `yaml:"authResendMaxRequests"` // separate limit for verification resend. Env: RATELIMIT_AUTH_RESEND_MAX
	AuthResendWindowSecs  *int `yaml:"authResendWindowSecs"`  // Env: RATELIMIT_AUTH_RESEND_WINDOW
	GuestMaxRequests      *int `yaml:"guestMaxRequests"`
	GuestWindowSecs       *int `yaml:"guestWindowSecs"`
	APIMaxRequests        *int `yaml:"apiMaxRequests"`
	APIWindowSecs         *int `yaml:"apiWindowSecs"`
}

// ConfigInt accepts YAML int or quoted-string numeric values.
// Logs warning when string path triggered to encourage migration to bare int.
type ConfigInt int64

func (f *ConfigInt) UnmarshalYAML(unmarshal func(any) error) error {
	var i int64
	if err := unmarshal(&i); err == nil {
		*f = ConfigInt(i)
		return nil
	}

	var s string
	if err := unmarshal(&s); err != nil {
		return err
	}
	if s == "" {
		*f = 0
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return err
	}
	log.Warn().Str("value", s).Msg("config field uses quoted string, use bare integer instead")
	*f = ConfigInt(n)
	return nil
}

func (f ConfigInt) MarshalYAML() (any, error) { return int64(f), nil }
func (f ConfigInt) Int() int                  { return int(f) }
func (f ConfigInt) Int64() int64              { return int64(f) }

var (
	config *Config
	once   sync.Once
)

// Load reads the configuration file and returns a Config struct

// envIsTruthy reports whether an environment variable value is a truthy flag ("true" or "1").
func envIsTruthy(v string) bool {
	return v == "true" || v == "1"
}

func Load(configPath string) (*Config, error) {
	var loadErr error
	once.Do(func() {
		config = &Config{}

		data, err := os.ReadFile(configPath)
		if err != nil {
			if os.IsNotExist(err) {
				loadErr = fmt.Errorf(
					"configuration file not found: %s\n\n"+
						"Create one by copying the example:\n"+
						"  cp config.local.yaml.example config.yaml\n"+
						"Or specify a custom path:\n"+
						"  CONFIG_PATH=/path/to/config.yaml bedrud run",
					configPath,
				)
			} else {
				loadErr = fmt.Errorf("failed to read configuration file %s: %w", configPath, err)
			}
			return
		}

		err = yaml.Unmarshal(data, config)
		if err != nil {
			loadErr = fmt.Errorf("invalid configuration in %s: %w", configPath, err)
			return
		}

		// Override with environment variables if they exist
		if envPort := os.Getenv("SERVER_PORT"); envPort != "" {
			config.Server.Port = envPort
		}
		if envHTTPPort := os.Getenv("SERVER_HTTP_PORT"); envHTTPPort != "" {
			config.Server.HTTPPort = envHTTPPort
		}
		if envEnableTLS := os.Getenv("SERVER_ENABLE_TLS"); envEnableTLS != "" {
			if b, err := strconv.ParseBool(envEnableTLS); err == nil {
				config.Server.EnableTLS = b
			}
		}
		if envCertFile := os.Getenv("SERVER_CERT_FILE"); envCertFile != "" {
			config.Server.CertFile = envCertFile
		}
		if envKeyFile := os.Getenv("SERVER_KEY_FILE"); envKeyFile != "" {
			config.Server.KeyFile = envKeyFile
		}
		if envDomain := os.Getenv("SERVER_DOMAIN"); envDomain != "" {
			config.Server.Domain = envDomain
		}
		if envEmail := os.Getenv("SERVER_EMAIL"); envEmail != "" {
			config.Server.Email = envEmail
		}
		if envUseACME := os.Getenv("SERVER_USE_ACME"); envUseACME != "" {
			if b, err := strconv.ParseBool(envUseACME); err == nil {
				config.Server.UseACME = b
			}
		}
		if envACMEChallenge := os.Getenv("SERVER_ACME_CHALLENGE"); envACMEChallenge != "" {
			config.Server.ACME.Challenge = envACMEChallenge
		}
		if envACMEDNSProvider := os.Getenv("SERVER_ACME_DNS_PROVIDER"); envACMEDNSProvider != "" {
			config.Server.ACME.DNSProvider = envACMEDNSProvider
		}
		if envCF := os.Getenv("CLOUDFLARE_API_TOKEN"); envCF != "" {
			config.Server.ACME.CloudflareAPIToken = envCF
		} else if envCF := os.Getenv("CF_API_TOKEN"); envCF != "" {
			config.Server.ACME.CloudflareAPIToken = envCF
		}
		if envTrustedProxies := os.Getenv("SERVER_TRUSTED_PROXIES"); envTrustedProxies != "" {
			config.Server.TrustedProxies = strings.Split(envTrustedProxies, ",")
		}
		if envProxyHeader := os.Getenv("SERVER_PROXY_HEADER"); envProxyHeader != "" {
			config.Server.ProxyHeader = envProxyHeader
		}
		if envCertAlgorithm := os.Getenv("SERVER_CERT_ALGORITHM"); envCertAlgorithm != "" {
			config.Server.CertAlgorithm = envCertAlgorithm
		}
		if envMaxRoomsPerUser := os.Getenv("SERVER_MAX_ROOMS_PER_USER"); envMaxRoomsPerUser != "" {
			if i, err := strconv.Atoi(envMaxRoomsPerUser); err == nil {
				config.Server.MaxRoomsPerUser = i
			}
		}
		if envMaxParticipantsLimit := os.Getenv("SERVER_MAX_PARTICIPANTS_LIMIT"); envMaxParticipantsLimit != "" {
			if i, err := strconv.Atoi(envMaxParticipantsLimit); err == nil {
				config.Server.MaxParticipantsLimit = i
			}
		}
		if dbHost := os.Getenv("DB_HOST"); dbHost != "" {
			config.Database.Host = dbHost
		}
		if dbPort := os.Getenv("DB_PORT"); dbPort != "" {
			config.Database.Port = dbPort
		}
		if dbUser := os.Getenv("DB_USER"); dbUser != "" {
			config.Database.User = dbUser
		}
		if dbPass := os.Getenv("DB_PASSWORD"); dbPass != "" {
			config.Database.Password = dbPass
		}
		if dbName := os.Getenv("DB_NAME"); dbName != "" {
			config.Database.DBName = dbName
		}
		if dbType := os.Getenv("DB_TYPE"); dbType != "" {
			config.Database.Type = dbType
		}
		if dbPath := os.Getenv("DB_PATH"); dbPath != "" {
			config.Database.Path = dbPath
		}
		if livekitHost := os.Getenv("LIVEKIT_HOST"); livekitHost != "" {
			config.LiveKit.Host = livekitHost
		}
		if livekitHostLocal := os.Getenv("LIVEKIT_HOST_LOCAL"); livekitHostLocal != "" {
			config.LiveKit.HostLocal = livekitHostLocal
		}
		if livekitInternalHost := os.Getenv("LIVEKIT_INTERNAL_HOST"); livekitInternalHost != "" {
			config.LiveKit.InternalHost = livekitInternalHost
		}
		if livekitApiKey := os.Getenv("LIVEKIT_API_KEY"); livekitApiKey != "" {
			config.LiveKit.APIKey = livekitApiKey
		}
		if livekitApiSecret := os.Getenv("LIVEKIT_API_SECRET"); livekitApiSecret != "" {
			config.LiveKit.APISecret = livekitApiSecret
		}
		if livekitConfigPath := os.Getenv("LIVEKIT_CONFIG_PATH"); livekitConfigPath != "" {
			config.LiveKit.ConfigPath = livekitConfigPath
		}
		if livekitNodeIP := os.Getenv("LIVEKIT_NODE_IP"); livekitNodeIP != "" {
			config.LiveKit.NodeIP = livekitNodeIP
		}
		if v := os.Getenv("LIVEKIT_EXTERNAL"); v != "" {
			if b, err := strconv.ParseBool(v); err == nil {
				config.LiveKit.External = b
			}
		}
		if v := os.Getenv("LIVEKIT_SKIP_TLS_VERIFY"); v != "" {
			if b, err := strconv.ParseBool(v); err == nil {
				config.LiveKit.SkipTLSVerify = b
			}
		}
		if jwtSecret := os.Getenv("JWT_SECRET"); jwtSecret != "" {
			config.Auth.JWTSecret = jwtSecret
		}
		if frontendURL := os.Getenv("AUTH_FRONTEND_URL"); frontendURL != "" {
			config.Auth.FrontendURL = frontendURL
		}
		if ttl := os.Getenv("AUTH_PASSKEY_CHALLENGE_TTL"); ttl != "" {
			if n, err := strconv.Atoi(ttl); err == nil {
				config.Auth.PasskeyChallengeTTL = n
			}
		}
		if v := os.Getenv("AUTH_REQUIRE_EMAIL_VERIFICATION"); envIsTruthy(v) {
			config.Auth.RequireEmailVerification = true
		}
		if v := os.Getenv("AUTH_VERIFICATION_COOLDOWN_MINS"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				config.Auth.VerificationEmailCooldownMins = n
			}
		}
		if v := os.Getenv("AUTH_RESET_TOKEN_TTL_HOURS"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				config.Auth.ResetTokenTTLHours = n
			}
		}
		if v := os.Getenv("AUTH_VERIFICATION_TOKEN_TTL_HOURS"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				config.Auth.VerificationTokenTTLHours = n
			}
		}
		if v := os.Getenv("AUTH_UNVERIFIED_ACCOUNT_TTL_HOURS"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				config.Auth.UnverifiedAccountTTLHours = n
			}
		}
		// A zero duration would issue access tokens that are expired on arrival.
		if config.Auth.TokenDuration <= 0 {
			log.Warn().Int("tokenDuration", config.Auth.TokenDuration.Int()).Int("default", DefaultTokenDurationHours).
				Msg("auth.tokenDuration missing or not positive; using default")
			config.Auth.TokenDuration = DefaultTokenDurationHours
		}

		// CORS environment variable overrides
		if corsAllowedOrigins := os.Getenv("CORS_ALLOWED_ORIGINS"); corsAllowedOrigins != "" {
			config.Cors.AllowedOrigins = corsAllowedOrigins
		}
		if corsAllowedHeaders := os.Getenv("CORS_ALLOWED_HEADERS"); corsAllowedHeaders != "" {
			config.Cors.AllowedHeaders = corsAllowedHeaders
		}
		if corsAllowedMethods := os.Getenv("CORS_ALLOWED_METHODS"); corsAllowedMethods != "" {
			config.Cors.AllowedMethods = corsAllowedMethods
		}
		if corsAllowCredentials := os.Getenv("CORS_ALLOW_CREDENTIALS"); corsAllowCredentials != "" {
			if b, err := strconv.ParseBool(corsAllowCredentials); err == nil {
				config.Cors.AllowCredentials = b
			}
		}
		if corsExposeHeaders := os.Getenv("CORS_EXPOSE_HEADERS"); corsExposeHeaders != "" {
			config.Cors.ExposeHeaders = corsExposeHeaders
		}
		if corsMaxAge := os.Getenv("CORS_MAX_AGE"); corsMaxAge != "" {
			if i, err := strconv.Atoi(corsMaxAge); err == nil {
				config.Cors.MaxAge = ConfigInt(i)
			}
		}

		// Chat upload quota environment variable overrides
		if v := os.Getenv("CHAT_MAX_UPLOAD_BYTES_PER_USER"); v != "" {
			if i, err := strconv.ParseInt(v, 10, 64); err == nil {
				config.Chat.MaxUploadBytesPerUser = i
			}
		}
		if v := os.Getenv("CHAT_GLOBAL_DISK_THRESHOLD_BYTES"); v != "" {
			if i, err := strconv.ParseInt(v, 10, 64); err == nil {
				config.Chat.GlobalDiskThresholdBytes = i
			}
		}
		if v := os.Getenv("CHAT_MAX_MESSAGE_COUNT"); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				config.Chat.MaxMessageCount = i
			}
		}
		if v := os.Getenv("CHAT_MESSAGE_TTL_HOURS"); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				config.Chat.MessageTTLHours = i
			}
		}

		// Welcome sound limit environment variable overrides
		if v := os.Getenv("WELCOME_SOUND_MAX_BYTES"); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				config.WelcomeSound.MaxBytes = i
			}
		}
		if v := os.Getenv("WELCOME_SOUND_MAX_DURATION_SECONDS"); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				config.WelcomeSound.MaxDurationSeconds = i
			}
		}
		if v := os.Getenv("WELCOME_SOUND_MAX_PEAK_DBFS"); v != "" {
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				config.WelcomeSound.MaxPeakDbfs = f
			}
		}
		if v := os.Getenv("WELCOME_SOUND_MAX_LOUDNESS_LUFS"); v != "" {
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				config.WelcomeSound.MaxLoudnessLufs = f
			}
		}

		// Rate limit environment variable overrides
		if v := os.Getenv("RATELIMIT_AUTH_MAX"); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				config.RateLimit.AuthMaxRequests = &i
			}
		}
		if v := os.Getenv("RATELIMIT_AUTH_WINDOW"); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				config.RateLimit.AuthWindowSecs = &i
			}
		}
		if v := os.Getenv("RATELIMIT_GUEST_MAX"); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				config.RateLimit.GuestMaxRequests = &i
			}
		}
		if v := os.Getenv("RATELIMIT_GUEST_WINDOW"); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				config.RateLimit.GuestWindowSecs = &i
			}
		}
		if v := os.Getenv("RATELIMIT_AUTH_RESEND_MAX"); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				config.RateLimit.AuthResendMaxRequests = &i
			}
		}
		if v := os.Getenv("RATELIMIT_AUTH_RESEND_WINDOW"); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				config.RateLimit.AuthResendWindowSecs = &i
			}
		}

		// API rate limit environment variable overrides
		if v := os.Getenv("RATELIMIT_API_MAX"); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				config.RateLimit.APIMaxRequests = &i
			}
		}
		if v := os.Getenv("RATELIMIT_API_WINDOW"); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				config.RateLimit.APIWindowSecs = &i
			}
		}

		// Queue environment variable overrides
		if v := os.Getenv("QUEUE_POLL_INTERVAL"); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				config.Queue.PollInterval = ConfigInt(i)
			}
		}
		if v := os.Getenv("QUEUE_MAX_ATTEMPTS"); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				config.Queue.MaxAttempts = i
			}
		}
		if v := os.Getenv("QUEUE_CONCURRENCY"); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				config.Queue.Concurrency = i
			}
		}

		// Email environment variable overrides
		if v := os.Getenv("EMAIL_SMTP_HOST"); v != "" {
			config.Email.SMTPHost = v
		}
		if v := os.Getenv("EMAIL_SMTP_PORT"); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				config.Email.SMTPPort = i
			}
		}
		if v := os.Getenv("EMAIL_USERNAME"); v != "" {
			config.Email.Username = v
		}
		if v := os.Getenv("EMAIL_PASSWORD"); v != "" {
			config.Email.Password = v
		}
		if v := os.Getenv("EMAIL_FROM_ADDRESS"); v != "" {
			config.Email.FromAddress = v
		}
		if v := os.Getenv("EMAIL_FROM_NAME"); v != "" {
			config.Email.FromName = v
		}
		if v := os.Getenv("EMAIL_TLS_SKIP_VERIFY"); envIsTruthy(v) {
			config.Email.TLSSkipVerify = true
		}
		if v := os.Getenv("EMAIL_SMTPS_MODE"); envIsTruthy(v) {
			config.Email.SMTPSMode = true
		}

		// Recording retention environment variable overrides
		if v := os.Getenv("RECORDING_RETENTION_HOURS"); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				config.Recording.RetentionHours = i
			}
		}
		if v := os.Getenv("RECORDING_CLEANUP_INTERVAL_HOURS"); v != "" {
			if i, err := strconv.Atoi(v); err == nil {
				config.Recording.CleanupIntervalHours = i
			}
		}

		// WebXDC (experimental)
		if v := os.Getenv("WEBXDC_ENABLED"); v != "" {
			if b, err := strconv.ParseBool(v); err == nil {
				config.Webxdc.Enabled = b
			} else if envIsTruthy(v) {
				config.Webxdc.Enabled = true
			}
		}
		if v := os.Getenv("WEBXDC_BASE_DOMAIN"); v != "" {
			config.Webxdc.BaseDomain = strings.TrimSpace(v)
		}
		if v := os.Getenv("WEBXDC_UPLOAD_POLICY"); v != "" {
			config.Webxdc.UploadPolicy = strings.TrimSpace(v)
		}
		if v := os.Getenv("WEBXDC_DEV_PATH_MODE"); v != "" {
			if b, err := strconv.ParseBool(v); err == nil {
				config.Webxdc.DevPathMode = b
			} else if envIsTruthy(v) {
				config.Webxdc.DevPathMode = true
			}
		}
		if v := os.Getenv("WEBXDC_PUBLIC_BASE_URL"); v != "" {
			config.Webxdc.PublicBaseURL = strings.TrimSpace(v)
		}
		if v := os.Getenv("WEBXDC_PUBLIC_PORT"); v != "" {
			config.Webxdc.PublicPort = strings.TrimSpace(v)
		}
		if v := os.Getenv("WEBXDC_GALLERY_ENABLED"); v != "" {
			if b, err := strconv.ParseBool(v); err == nil {
				config.Webxdc.Gallery.Enabled = b
			}
		}
		config.Webxdc.applyDefaults()
		// Defaults that depend on server.port
		if config.Webxdc.PublicPort == "" && isLocalDevHost(config.Webxdc.BaseDomain) {
			port := strings.TrimSpace(config.Server.Port)
			if port == "" {
				port = "7071"
			}
			config.Webxdc.PublicPort = port
		}
		if config.Webxdc.UsePathMode() && config.Webxdc.PublicBaseURL == "" {
			port := strings.TrimSpace(config.Webxdc.PublicPort)
			if port == "" {
				port = strings.TrimSpace(config.Server.Port)
			}
			if port == "" {
				port = "7071"
			}
			config.Webxdc.PublicBaseURL = "http://localhost:" + port
		}
		if err := config.Webxdc.Validate(config.Server.Domain); err != nil {
			log.Warn().Err(err).Msg("webxdc config invalid; WebXDC subsystem will stay disabled")
			config.Webxdc.Enabled = false
		}
	})

	return config, loadErr
}

func (w *WebxdcConfig) applyDefaults() {
	if w.UploadPolicy == "" {
		w.UploadPolicy = "owner_mod"
	}
	if w.StorageDir == "" {
		w.StorageDir = "./data/webxdc"
	}
	if w.TicketTTLMinutes <= 0 {
		w.TicketTTLMinutes = 10
	}
	if w.MaxArchiveBytes <= 0 {
		w.MaxArchiveBytes = 10 << 20
	}
	if w.MaxUncompressedTotal <= 0 {
		w.MaxUncompressedTotal = 30 << 20
	}
	if w.MaxEntries <= 0 {
		w.MaxEntries = 500
	}
	if w.MaxSingleFileBytes <= 0 {
		w.MaxSingleFileBytes = 5 << 20
	}
	if w.StatusLogMaxUpdates <= 0 {
		w.StatusLogMaxUpdates = 500
	}
	if w.SendUpdateMaxSize <= 0 {
		w.SendUpdateMaxSize = 128000
	}
	if w.SendUpdateIntervalMs <= 0 {
		w.SendUpdateIntervalMs = 10000
	}
	if w.Gallery.Source == "" {
		w.Gallery.Source = "local"
	}
}

// UsePathMode is true only when explicitly enabled (devPathMode: true).
// Default local setup uses subdomains: webxdc-{id}.localhost:{port}.
func (w *WebxdcConfig) UsePathMode() bool {
	return w != nil && w.DevPathMode
}

func isLocalDevHost(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	if i := strings.IndexByte(s, ':'); i >= 0 {
		s = s[:i]
	}
	return s == "localhost" || s == "127.0.0.1" || strings.HasSuffix(s, ".localhost")
}

// Validate checks experimental WebXDC config. When disabled, always ok.
func (w *WebxdcConfig) Validate(serverDomain string) error {
	if !w.Enabled {
		return nil
	}
	domain := strings.TrimSpace(serverDomain)
	pathMode := w.UsePathMode()
	if pathMode {
		// Local make dev: allow localhost domain / baseDomain.
		if domain == "" {
			return fmt.Errorf("webxdc.enabled requires server.domain (use localhost for make dev)")
		}
		if looksLikeIP(domain) && !isLocalDevHost(domain) {
			return fmt.Errorf("webxdc.enabled requires server.domain (hostname), not IP-only")
		}
	} else {
		if domain == "" || looksLikeIP(domain) {
			return fmt.Errorf("webxdc.enabled requires server.domain (hostname), not IP-only")
		}
	}
	base := strings.TrimSpace(w.BaseDomain)
	if base == "" {
		return fmt.Errorf("webxdc.enabled requires webxdc.baseDomain (e.g. wx.example.com or localhost)")
	}
	if looksLikeIP(base) && !isLocalDevHost(base) {
		return fmt.Errorf("webxdc.enabled requires webxdc.baseDomain (e.g. wx.example.com), not IP-only")
	}
	if w.UploadPolicy != "owner_mod" && w.UploadPolicy != "any_member" {
		return fmt.Errorf("webxdc.uploadPolicy must be owner_mod or any_member")
	}
	return nil
}

// Active is true when WebXDC should run.
func (w *WebxdcConfig) Active(serverDomain string) bool {
	return w.Enabled && w.Validate(serverDomain) == nil
}

func looksLikeIP(s string) bool {
	s = strings.TrimSpace(s)
	if strings.Count(s, ".") == 3 {
		parts := strings.Split(s, ".")
		ok := true
		for _, p := range parts {
			if p == "" {
				ok = false
				break
			}
			for _, c := range p {
				if c < '0' || c > '9' {
					ok = false
					break
				}
			}
			if !ok {
				break
			}
		}
		if ok {
			return true
		}
	}
	if strings.Contains(s, ":") && !strings.Contains(s, ".") {
		return !strings.ContainsAny(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ")
	}
	return false
}

// Get returns the loaded configuration.
// Panics if config not loaded. Use GetSafe() for cases where config may not be initialized.
func Get() *Config {
	if config == nil {
		panic("Config not loaded")
	}
	return config
}

// GetSafe returns the loaded configuration or nil if Load() hasn't been called.
func GetSafe() *Config {
	return config
}

// SetForTest sets the global config for testing purposes only.
// This bypasses the sync.Once in Load and should only be used in tests.
func SetForTest(cfg *Config) {
	config = cfg
}

// ResetLoadForTest clears the config singleton so Load can run again (tests only).
func ResetLoadForTest() {
	once = sync.Once{}
	config = nil
}

// GetDSN returns the PostgreSQL connection string
func (c *DatabaseConfig) GetDSN() string {
	return "postgresql://" + c.User + ":" + c.Password + "@" + c.Host + ":" + c.Port + "/" + c.DBName + "?sslmode=" + c.SSLMode
}
