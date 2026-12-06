import { useNavigate } from '@tanstack/react-router'
import { useAuthStore } from '#/lib/auth.store'
import { type ServerUser, toUser, useUserStore } from '#/lib/user.store'

export interface AuthResponse {
  user: ServerUser
  tokens: {
    accessToken: string
    refreshToken: string
  }
}

/**
 * Hook that returns a function to handle a successful auth response:
 * stores tokens, stores user, and navigates to the given path.
 */
export function useHandleAuthSuccess() {
  const navigate = useNavigate()
  const storeSession = useStoreAuthSession()

  return (res: AuthResponse, redirectTo?: string) => {
    storeSession(res)
    navigate({ to: redirectTo ?? '/dashboard' })
  }
}

/**
 * Hook that returns a function storing a successful auth response's tokens and user without
 * navigating, for pages that have one more step to show before leaving.
 */
export function useStoreAuthSession() {
  const setTokens = useAuthStore((s) => s.setTokens)
  const setUser = useUserStore((s) => s.setUser)

  return (res: AuthResponse) => {
    setTokens(res.tokens)
    setUser(toUser(res.user))
  }
}
