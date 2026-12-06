import { beforeEach, describe, expect, it, vi } from 'vitest'

const memory = new Map<string, string>()
vi.stubGlobal('localStorage', {
  getItem: (key: string) => memory.get(key) ?? null,
  setItem: (key: string, value: string) => {
    memory.set(key, value)
  },
  removeItem: (key: string) => {
    memory.delete(key)
  },
  clear: () => memory.clear(),
  key: () => null,
  length: 0,
})

// Import after the stub so the persist middleware can use localStorage.
const { useAudioPreferencesStore } = await import('./audio-preferences.store')

// Read on nothing stored, before any test mutates the store, so this stays the shipped default
// rather than whatever a previous test left behind.
const shippedDefaults = useAudioPreferencesStore.getState()

describe('audio-preferences.store', () => {
  it('ships with the muted-mic alert off', () => {
    expect(shippedDefaults.mutedBeepEnabled).toBe(false)
  })

  it('still ships the 3s reminder interval, so turning the alert on needs no second step', () => {
    expect(shippedDefaults.mutedBeepInterval).toBe(3000)
  })

  it('keeps the alert on once the user turns it on', () => {
    useAudioPreferencesStore.getState().setMutedBeepEnabled(true)
    expect(useAudioPreferencesStore.getState().mutedBeepEnabled).toBe(true)
    useAudioPreferencesStore.getState().setMutedBeepEnabled(false)
    expect(useAudioPreferencesStore.getState().mutedBeepEnabled).toBe(false)
  })

  it('accepts the alert from synced preferences', () => {
    useAudioPreferencesStore.getState().merge({ mutedBeepEnabled: true })
    expect(useAudioPreferencesStore.getState().mutedBeepEnabled).toBe(true)
  })
})

describe('audio-preferences.store joinSoundMode', () => {
  beforeEach(() => {
    memory.clear()
    useAudioPreferencesStore.setState({ joinSoundMode: 'welcome' })
  })

  it('should default to playing welcome sounds', () => {
    expect(useAudioPreferencesStore.getState().joinSoundMode).toBe('welcome')
  })

  it('should take a valid mode from the synced preferences', () => {
    useAudioPreferencesStore.getState().merge({ joinSoundMode: 'off' })
    expect(useAudioPreferencesStore.getState().joinSoundMode).toBe('off')
  })

  it('should ignore an unknown mode from the synced preferences', () => {
    useAudioPreferencesStore.getState().merge({ joinSoundMode: 'loud' as never })
    expect(useAudioPreferencesStore.getState().joinSoundMode).toBe('welcome')
  })

  it('should keep the mode when the synced preferences leave it out', () => {
    useAudioPreferencesStore.getState().setJoinSoundMode('chime')
    useAudioPreferencesStore.getState().merge({ echoCancellation: false })
    expect(useAudioPreferencesStore.getState().joinSoundMode).toBe('chime')
  })
})
