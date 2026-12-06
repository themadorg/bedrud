import { describe, expect, it } from 'vitest'
import { isGuestJoinBlocked } from './use-public-settings'

describe('isGuestJoinBlocked', () => {
  it('should allow guests on open and invite-only instances with guest login on', () => {
    expect(isGuestJoinBlocked({ registrationEnabled: true, guestLoginEnabled: true })).toBe(false)
  })

  it('should block guests when registration is closed or guest login is off', () => {
    expect(isGuestJoinBlocked({ registrationEnabled: false, guestLoginEnabled: true })).toBe(true)
    expect(isGuestJoinBlocked({ registrationEnabled: true, guestLoginEnabled: false })).toBe(true)
  })
})
