import { useLocalParticipant, useRoomContext } from '@livekit/components-react'
import { type Participant, RoomEvent } from 'livekit-client'
import { useEffect, useRef } from 'react'
import { useAudioPreferencesStore } from '#/lib/audio-preferences.store'
import { resolveAvatarUrl } from '#/lib/avatar-url'
import { closeCtx, playChat, playJoin, playLeave, playMutedBeep, playWelcome } from '#/lib/meeting-sounds'
import { captureLevel, SAMPLE_INTERVAL_MS, SpeechLevelTracker } from '#/lib/speech-level-tracker'
import { getPublicSettings } from '#/lib/use-public-settings'
import { chooseJoinSound, type JoinSound } from './joinSound'
import { useMeetingChatContext, useMeetingRoomContext } from './MeetingContext'
import { fetchMeetingParticipantProfile } from './meetingParticipantProfile'

/**
 * Invisible component that plays notification sounds for meeting events:
 * - Participant joins / leaves
 * - New chat message (from others)
 * - Talking while muted (monitors mic input independently)
 */
export function MeetingSoundEffects() {
  const room = useRoomContext()
  const { chatMessages } = useMeetingChatContext()

  // Close shared AudioContext on unmount (prevents mobile audio issues from long-lived context)
  useEffect(() => {
    return () => {
      closeCtx().catch(() => {})
    }
  }, [])

  // ── Join / Leave sounds ──────────────────────────────────────
  // Use RoomEvent directly for accurate join/leave detection rather
  // than diffing the participants array (which can change for other reasons).
  const mountedRef = useRef(false)

  useEffect(() => {
    // Skip sounds during initial mount — we don't want a blast of join sounds
    // for everyone already in the room.
    if (!mountedRef.current) {
      mountedRef.current = true
      return
    }
  }, [])

  const { roomId, isSelfDeafened, isServerDeafened } = useMeetingRoomContext()
  const deafenedRef = useRef(false)
  deafenedRef.current = isSelfDeafened || isServerDeafened
  const welcomeSoundsEnabledRef = useRef(false)
  // Outlives LiveKit reconnects, so a flapping peer gets the chime instead of their clip again.
  const welcomePlayedAtRef = useRef(new Map<string, number>())
  const welcomePlayingRef = useRef(false)

  useEffect(() => {
    void getPublicSettings()
      .then((settings) => {
        welcomeSoundsEnabledRef.current = settings.welcomeSound?.enabled ?? false
      })
      .catch(() => {})
  }, [])

  useEffect(() => {
    function play(sound: JoinSound, identity: string, welcomeSoundUrl?: string) {
      if (sound === 'chime') playJoin()
      if (sound !== 'welcome' || !welcomeSoundUrl) return
      welcomePlayedAtRef.current.set(identity, Date.now())
      welcomePlayingRef.current = true
      playWelcome(welcomeSoundUrl)
        .catch(() => playJoin())
        .finally(() => {
          welcomePlayingRef.current = false
        })
    }

    // Reads the live state at the moment of deciding, since the profile fetch takes time.
    function decide(identity: string, joinedAt: number, welcomeSoundUrl?: string): JoinSound {
      const now = Date.now()
      return chooseJoinSound({
        mode: useAudioPreferencesStore.getState().joinSoundMode,
        deafened: deafenedRef.current,
        welcomeSoundsEnabled: welcomeSoundsEnabledRef.current,
        welcomeSoundUrl,
        lastPlayedAt: welcomePlayedAtRef.current.get(identity),
        welcomePlaying: welcomePlayingRef.current,
        waitedMs: now - joinedAt,
        now,
      })
    }

    async function onParticipantJoined(participant: Participant) {
      const { identity } = participant
      const joinedAt = Date.now()
      // Only fetch the profile when its clip could actually play.
      const clipPossible =
        useAudioPreferencesStore.getState().joinSoundMode === 'welcome' && welcomeSoundsEnabledRef.current
      if (!clipPossible) {
        play(decide(identity, joinedAt), identity)
        return
      }
      const profile = await fetchMeetingParticipantProfile(roomId, identity)
      const welcomeSoundUrl = resolveAvatarUrl(profile?.welcomeSoundUrl)
      play(decide(identity, joinedAt, welcomeSoundUrl), identity, welcomeSoundUrl)
    }

    const onConnect = (participant: Participant) => {
      if (mountedRef.current) void onParticipantJoined(participant)
    }
    const onDisconnect = () => {
      if (mountedRef.current) playLeave()
    }

    room.on(RoomEvent.ParticipantConnected, onConnect)
    room.on(RoomEvent.ParticipantDisconnected, onDisconnect)
    return () => {
      room.off(RoomEvent.ParticipantConnected, onConnect)
      room.off(RoomEvent.ParticipantDisconnected, onDisconnect)
    }
  }, [room, roomId])

  // ── Chat message sound ───────────────────────────────────────
  const chatLenRef = useRef(chatMessages.length)

  useEffect(() => {
    const prev = chatLenRef.current
    chatLenRef.current = chatMessages.length
    if (chatMessages.length <= prev) return

    // Only play sound for messages from others
    const latest = chatMessages[chatMessages.length - 1]
    if (!latest?.isLocal) {
      playChat()
    }
  }, [chatMessages])

  // ── Muted-mic detection ──────────────────────────────────────
  // When the user is muted, open a separate mic stream and watch for
  // speech. If detected, play a short beep so they know they're muted.
  useMutedMicMonitor()

  return null
}

// ── Hook: monitor mic input while muted ────────────────────────

function useMutedMicMonitor() {
  const { isSelfDeafened } = useMeetingRoomContext()
  // useLocalParticipant is a reactive hook — re-renders when mic state changes.
  // room.localParticipant.isMicrophoneEnabled is a plain property that does NOT
  // trigger React re-renders, which caused the monitor to stay active after unmuting.
  const { isMicrophoneEnabled } = useLocalParticipant()
  const pushToTalkEnabled = useAudioPreferencesStore((s) => s.pushToTalkEnabled)
  const mutedBeepEnabled = useAudioPreferencesStore((s) => s.mutedBeepEnabled)
  const mutedBeepInterval = useAudioPreferencesStore((s) => s.mutedBeepInterval)
  // The interval lives in a ref so changing it does not restart the tick loop. The enabled flag
  // does not: turning the reminder off has to release the monitoring stream, not just stay quiet.
  const beepIntervalRef = useRef(mutedBeepInterval)
  useEffect(() => {
    beepIntervalRef.current = mutedBeepInterval
  }, [mutedBeepInterval])

  useEffect(() => {
    // Only monitor when the reminder is on, the mic is disabled, and the user is NOT deafened
    // (deafened users intentionally silenced everything — don't nag them). The reminder belongs in
    // this guard rather than in the tick: without it, a second capture stream, an AudioContext and
    // a frame loop ran for the rest of the meeting to compute an RMS nothing would act on, and
    // that is now the default case.
    if (!mutedBeepEnabled || isMicrophoneEnabled || isSelfDeafened || pushToTalkEnabled) return

    let cancelled = false
    let stream: MediaStream | null = null
    let sampleTimer: ReturnType<typeof setInterval> | undefined
    let lastBeepAt = 0
    let ac: AudioContext | null = null

    async function start() {
      try {
        stream = await navigator.mediaDevices.getUserMedia({ audio: true })
      } catch {
        return // no mic permission — nothing we can do
      }
      if (cancelled) {
        stream.getTracks().forEach((t) => {
          t.stop()
        })
        return
      }

      ac = new AudioContext()
      const source = ac.createMediaStreamSource(stream)
      const analyser = ac.createAnalyser()
      analyser.fftSize = 512
      source.connect(analyser)
      const data = new Float32Array(analyser.fftSize)
      // Speech is judged against this microphone's own noise floor; a fixed bar missed quiet mics and fired on hot ones.
      const tracker = new SpeechLevelTracker()

      function sample() {
        analyser.getFloatTimeDomainData(data)
        let sum = 0
        for (let i = 0; i < data.length; i++) sum += data[i] * data[i]
        const isSpeech = tracker.isSpeech(captureLevel(Math.sqrt(sum / data.length)))

        if (isSpeech && Date.now() - lastBeepAt > beepIntervalRef.current) {
          lastBeepAt = Date.now()
          playMutedBeep()
        }
      }
      sampleTimer = setInterval(sample, SAMPLE_INTERVAL_MS)
    }

    start()
    return () => {
      cancelled = true
      clearInterval(sampleTimer)
      stream?.getTracks().forEach((t) => {
        t.stop()
      })
      ac?.close()
    }
  }, [mutedBeepEnabled, isMicrophoneEnabled, isSelfDeafened, pushToTalkEnabled])
}
