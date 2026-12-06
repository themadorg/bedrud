import { useEffect, useState } from 'react'
import { api } from '#/lib/api'
import { cn } from '@/lib/utils'

/**
 * The build version this instance reports on its health probe (`/api/health`), which needs no
 * session.
 *
 * Null until the request settles, and null again if it fails: the version is a label, so a
 * failed fetch renders nothing instead of an error.
 */
export function useAppVersion(): string | null {
  const [version, setVersion] = useState<string | null>(null)

  useEffect(() => {
    let cancelled = false
    void api
      .get<{ version?: string }>('/api/health')
      .then((health) => {
        if (!cancelled) setVersion(health.version || null)
      })
      .catch(() => {
        /* label only — nothing to report */
      })
    return () => {
      cancelled = true
    }
  }, [])

  return version
}

/** Renders the instance version, or nothing while it is unknown. */
export function AppVersion({ className }: { className?: string }) {
  const version = useAppVersion()
  if (!version) return null

  return (
    <p className={cn('text-[10px] text-muted-foreground', className)}>
      <span className="font-mono">bedrud</span> {version}
    </p>
  )
}
