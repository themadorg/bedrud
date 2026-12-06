// @vitest-environment node
//
// This file reads a component's source from disk, so it runs in Node rather than jsdom: jsdom's URL
// resolves `import.meta.url` against http://localhost instead of the file system.
import { readFileSync } from 'node:fs'
import { describe, expect, it } from 'vitest'

const sheetSource = readFileSync(new URL('./BedrudSheet.tsx', import.meta.url), 'utf8')
const handleSource = readFileSync(new URL('./BedrudSheetHandle.tsx', import.meta.url), 'utf8')

describe('BedrudSheet', () => {
  it('should wear the sheet corner, and only that corner', () => {
    expect(sheetSource).toMatch(/\brounded-t-3xl\b/)
    expect(sheetSource.match(/\brounded-(?!t-3xl)[a-z0-9-]+\b/g)).toBeNull()
  })

  it('should lift off the call behind it with the meeting sidebar container', () => {
    expect(sheetSource).toContain('var(--meet-sidebar)')
  })

  it('should clear the bottom safe area itself', () => {
    expect(sheetSource).toContain('env(safe-area-inset-bottom')
  })

  it('should take its ceiling from the meeting token rather than a second copy of the arithmetic', () => {
    expect(sheetSource).toContain('h-[var(--meet-sheet-max-height)]')
    expect(sheetSource).not.toContain('maxHeight')
  })

  it('should set that height rather than cap it, because vaul snaps against the content height', () => {
    // `max-h` alone leaves the content at its natural height, which makes vaul's 0.5 snap point half
    // of the content rather than half of the screen and translates the rest off the bottom.
    expect(sheetSource).not.toContain('max-h-[var(--meet-sheet-max-height)]')
  })

  it('should not introduce a breakpoint other than the shared one', () => {
    expect(sheetSource).not.toMatch(/(^|[\s"'`])(max-)?(sm|md):/)
  })

  it('should dim the call from the first snap point, as the Android scrim does', () => {
    // vaul fades the overlay in only from `fadeFromIndex`, which defaults to the last snap point.
    expect(sheetSource).toContain('fadeFromIndex={0}')
  })
})

describe('BedrudSheetHandle', () => {
  it('should draw the pill at the metrics Android uses', () => {
    expect(handleSource).toMatch(/\bh-1\b/)
    expect(handleSource).toMatch(/\bw-8\b/)
    expect(handleSource).toMatch(/\brounded-full\b/)
  })

  it('should share the pill with the controls pill, at the alpha both Android handles use', () => {
    expect(handleSource).toMatch(/export const HANDLE_PILL_CLASS = '[^']*\bopacity-55\b/)
  })

  it('should give the pill a target that meets the touch minimum', () => {
    expect(handleSource).toMatch(/\bh-12\b/)
  })

  it("should win the target's size over vaul's injected handle style", () => {
    // vaul's `[data-vaul-handle]` rule is unlayered, so it beats Tailwind's layered utilities.
    expect(handleSource).toContain('!h-12')
    expect(handleSource).toContain('!w-full')
  })

  it("should clear vaul's own drawn handle, so only the pill shows", () => {
    expect(handleSource).toContain('!bg-transparent')
    expect(handleSource).toContain('!opacity-100')
    expect(handleSource).toContain('!rounded-none')
  })

  it("should be vaul's own handle, so the tap and the drag stay with vaul", () => {
    expect(handleSource).toContain('Drawer.Handle')
  })

  it('should carry an accessible name, because vaul renders the handle as a bare div', () => {
    expect(handleSource).toContain('aria-label={label}')
  })

  it('should ignore the click that ends a drag, so a drag released on the handle does not also step', () => {
    expect(handleSource).toContain('isHandleTap(')
  })

  it("should record the press without replacing vaul's own pointerdown handler", () => {
    expect(handleSource).toContain('onPointerDownCapture')
    expect(handleSource).not.toMatch(/\bonPointerDown=/)
  })

  it("should drop vaul's preventCycle, which the handle's own tap already replaces", () => {
    expect(handleSource).not.toContain('preventCycle')
    expect(sheetSource).not.toContain('preventCycle')
  })
})

describe('the ui folder', () => {
  it('should carry exactly one sheet primitive', () => {
    expect(() => readFileSync(new URL('./sheet.tsx', import.meta.url))).toThrow()
  })
})
