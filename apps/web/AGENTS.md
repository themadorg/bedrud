# Bedrud Web — UI & Design System

This is the source of truth for all frontend design decisions.
Every agent or engineer touching the web app must follow these guidelines.

---

## Overhaul Complete (2026-05-16)

All 4 phases of shadcn/ui compliance overhaul are done:

| Phase | Scope | Status |
|-------|-------|--------|
| 1 — Mechanical Swaps | Replace raw `<button>`/`<input>`/`<label>`/`<select>`/`<div class="card...">` with Button, Input, Label, Select, Card, Badge, Skeleton from `ui/` | ✅ Done |
| 2 — Structural | Switch, RadioGroup, Tabs, Dialog, Separator, `cn()` for template-literals | ✅ Done |
| 3 — Meeting Room | 17 meeting files converted from 100% inline styles → Tailwind classes. `meeting.css` for shared meeting styles | ✅ Done |
| 4 — Cleanup | Gradient text removed, aurora blobs removed, extra glow pruned, inline `<style>` moved, hardcoded hex replaced | ✅ Done |

**Remaining (low priority):** `ParticipantContextMenu.tsx` — 55 inline styles, already uses shadcn components, mostly `color-mix` values for dark meeting theme.

---

## Core Philosophy

- **Semantic tokens over hardcoded hex.** Use `bg-primary`, `text-muted-foreground`, `border-input`, etc. — not `#6366f1` or `rgba(...)` for structural UI.
- **Prefer shadcn wrappers over raw HTML elements.** Use `<Button>`, `<Input>`, `<Label>`, `<Select>`, `<Switch>`, `<Tabs>`, `<Dialog>`, `<RadioGroup>`, `<Card>`, `<Badge>`, `<Separator>` from `@/components/ui/`.
- **No inline `style={}` except for truly dynamic values** (width/height computed from props, palette colors, `color-mix` that can't be Tailwind). Static layout must use Tailwind classes.
- **One focal point per page.** The primary action (a form, a button) owns the visual hierarchy. Everything else is subordinate.
- **Left-aligned, top-anchored layouts.** Avoid dead-center vertical layouts. Content should flow from a natural reading anchor.
- **Minimal decoration.** A single subtle background glow is enough atmosphere. No aurora meshes, no animated blobs, no stacked gradients.
- **Compact but breathable.** Use tight sizing (`h-9`, `h-10`) with enough `space-y-*` between sections to let content breathe.

---

## Colors

Use shadcn CSS variable tokens for all structural colors:

| Token | Use |
|---|---|
| `bg-background` | Page background |
| `bg-card` | Surfaces, sidebars |
| `bg-muted` | Tab bars, skeleton backgrounds |
| `bg-primary` / `text-primary-foreground` | CTAs, logo marks, active nav |
| `text-muted-foreground` | Secondary text, labels, placeholders |
| `border-input` / `border-border` | Form borders, dividers |
| `text-destructive` / `bg-destructive/10` | Errors |
| `bg-accent` / `text-accent-foreground` | Hover states |

**Hardcoded hex is only acceptable for:**
- Brand accent decorations where no token exists (e.g. emerald live dot: `bg-emerald-500`)
- The single background glow using `hsl(var(--primary))`

---

## Background Glow

One radial gradient glow per page, using the primary token:

```tsx
<div
  className="pointer-events-none absolute h-[500px] w-[500px] rounded-full opacity-[0.15] dark:opacity-[0.10] blur-[100px]"
  style={{ background: 'radial-gradient(circle, hsl(var(--primary)) 0%, transparent 70%)' }}
  aria-hidden
/>
```

Position it off to one side (top-right, top-left) — not dead center.
**No aurora mesh. No animated blobs. No grid overlays. No multiple layered glows.**

---

## Typography

- Page titles: `text-xl font-semibold tracking-tight` (dashboard) or `text-4xl font-semibold tracking-tight` (landing)
- Section labels: `text-[10px] font-semibold uppercase tracking-widest text-muted-foreground/50`
- Body / subtitles: `text-sm text-muted-foreground`
- Monospace (room slugs, codes, URLs): `font-mono text-sm`
- **No gradient text.** No `bg-clip-text text-transparent` with brand gradients on headings.

---

## Buttons

Use `bg-primary text-primary-foreground` with `rounded-md` or `rounded-lg`:

```tsx
// Primary
<button className="inline-flex items-center gap-2 rounded-md bg-primary px-3 py-2 text-sm font-medium text-primary-foreground transition-opacity hover:opacity-90">

// Ghost / secondary
<button className="rounded-md px-3 py-1.5 text-sm text-muted-foreground transition-colors hover:bg-accent hover:text-accent-foreground">
```

**No gradient buttons.** No `linear-gradient(135deg, #6366f1 ...)` on CTAs.
**No `active:scale-95`** — it feels cheap.

Corners come from the shared scale (`rounded-md` 12px for buttons, `rounded-lg` 12px for fields and inline banners, `rounded-xl` 16px for cards, menus and toasts, `rounded-3xl` 28px for sheets, `rounded-full` for badges, `rounded-sm` 8px for filter chips and icon-button hover fills, `rounded` 4px for the brand mark, the checkbox square and the tooltip). A hand-rolled control filled with `bg-primary` or `bg-destructive` takes `rounded-lg`, the same 12px the `<Button>` beside it renders; an icon-only button matches its siblings in the same group, or takes `rounded-sm` when it stands alone with a hover fill. A class string that lives in a `.ts` helper counts like one in a `.tsx` file, so any corner sweep runs with `--include="*.ts"` as well. The table with the Android token names is in the root `DESIGN.md`. Never `rounded-[Npx]`.

---

## Forms & Inputs

Plain border with focus ring via Tailwind utilities:

```tsx
<input className="h-10 rounded-lg border border-input bg-background px-3 text-sm outline-none focus-visible:ring-2 focus-visible:ring-ring" />
```

For a compound input (URL prefix + input + button), wrap in a border container and apply `focus-within:ring-2 focus-within:ring-ring`:

```tsx
<form className="flex items-center gap-0 rounded-lg border border-input bg-background focus-within:ring-2 focus-within:ring-ring">
  <span className="pl-4 font-mono text-sm text-muted-foreground/50 select-none">prefix/</span>
  <input className="h-10 flex-1 bg-transparent px-2 font-mono text-sm outline-none" />
  <button className="m-1 rounded-md bg-primary px-3 ...">Go</button>
</form>
```

**No focused gradient borders. No `boxShadow` glow on inputs.**

A switch row's text labels its switch, so a click on the text toggles it and a screen reader names the switch, as on Android. Give the `Switch` an `id` (from `useId()`) and make the row's title a `<label htmlFor>`; a row holding only inline text and the switch can be the `<label>` itself. Biome's `noLabelWithoutControl` does not see a component inside a label, so the `htmlFor` is needed either way. `ToggleRow` in `AudioSettingsPanel.tsx` takes a `controlId` for the same purpose.

---

## Navigation (Sidebar)

Active nav item uses primary tint — no hardcoded hex:

```tsx
className={cn(
  'flex items-center gap-3 rounded-md px-3 py-2 text-sm font-medium transition-colors',
  active
    ? 'bg-primary/10 text-primary'
    : 'text-muted-foreground hover:bg-accent hover:text-accent-foreground',
)}
```

Logo mark: `bg-primary` square/circle with `text-primary-foreground` icon inside.

---

## Cards & Surfaces

```tsx
// Standard card
<div className="rounded-xl border bg-card p-5">

// Empty state
<div className="rounded-xl border border-dashed py-20 text-center">

// Stat row
<div className="grid grid-cols-N divide-x divide-border rounded-lg border text-center">
```

No gradient card backgrounds. No colored border stripes.
Hover lift (`hover:-translate-y-0.5`) is acceptable on room cards only.

---

## Error & Status Feedback

```tsx
// Inline error (form, banner)
<div className="flex items-center gap-2 rounded-lg border border-destructive/30 bg-destructive/10 px-3 py-2 text-sm text-destructive">
  <AlertCircle className="h-4 w-4 shrink-0" />
  {message}
</div>
```

Parse raw JSON error bodies before displaying. Show the `error` or `message` field — never raw `{"error":"..."}` strings in the UI.

A failure is never reported by its own text. A catch that shows a message goes through `getErrorMessage(err, fallback)` in `src/lib/errors.ts`, not `err.message`. The sign-in, sign-up, password-reset and verification pages do; the meeting join, admin and WebXDC screens still read `err.message` and are moved over as they are touched. It reports:

- the **server's own explanation** when it sent one, since its wording beats any written here;
- **"Couldn't reach the server"**, or **"No internet connection"** when the browser is offline, for a request that never arrived. `api.ts` turns the browser's own fetch failure, which differs per engine ("Failed to fetch", "Load failed"), into a `NetworkError`;
- the call's own **fallback** for anything else. A built-in error's text (a `TypeError`, a `DOMException`) is English and technical and never reaches the reader.

A passkey ceremony reports through `passkeyErrorMessage` in `src/lib/webauthn.ts`, and closing the passkey picker (`isPasskeyCancelled`) is not reported at all, since it was the reader's own choice.

### Session refresh

Only the server refusing the session signs the reader out: a 4xx from `/api/auth/refresh` other than 408 and 429, or a success without a token pair. A refresh that never reaches the server, or meets a 5xx, a timeout or rate limiting, fails the call that needed it and keeps the session. `initialize()` keeps a persisted session through the same failures on page load, so an installed app opened offline or during an outage stays signed in. `refusesSession` in `src/lib/auth.store.ts` is the one place that decides.

### Chat images and the account token

A chat image's address is whatever the sender wrote. Only an image whose scheme, host and port are the account's server's own (`isOnServer` in `components/meeting/chat/chatImageOrigin.ts`) is fetched with the viewer's token and cookies; any other image is fetched without them.

---

## Status Indicators

| State | Pattern |
|---|---|
| Live / active | `<span className="h-1.5 w-1.5 rounded-full bg-emerald-500" />` |
| Inactive | `<span className="h-1.5 w-1.5 rounded-full bg-muted-foreground/30" />` |
| Label beside a name ("Admin") | `<Badge>` — a pill on `bg-accent-container text-accent-container-foreground` |
| Banned / restricted | `border border-warning/30 bg-warning/10 text-warning` — never the error red, since nothing failed |

Red is for real errors and irreversible actions only, and an error always comes with words. Toasts go
through `@/components/ui/sonner`; which kind a message takes is listed under Toasts in the root
`DESIGN.md`.

---

## Icons

Use **Lucide React** exclusively.

- `Radio` — bedrud logo mark
- `Lock` — encryption / private
- `Server` — self-hosted
- `AlertCircle` — errors
- `Plus` — create actions
- `ArrowRight` — navigation / submit

---

## Avatars

```tsx
<AvatarFallback className="bg-primary text-[10px] font-semibold text-primary-foreground">
  {initials}
</AvatarFallback>
```

No gradient avatar backgrounds.

---

## Animations

Avoid animations in the dashboard. On landing pages, a single subtle keyframe is acceptable if purposeful.

**Never use:**
- `aurora-drift`
- `beacon` pulse rings
- `float` vertical bob
- `blob` morph
- `bg-clip-text text-transparent` (gradient text — banned)

**Acceptable:**
- `animate-pulse` on skeleton loaders
- `animate-spin` on loading spinners
- `@keyframes meet-speak-bar` for meeting waveform animation
- `@keyframes meet-connecting-spin` for meeting spinner
- `@keyframes wave` for auth layout waveform

The Android client shows a morphing shape while a screen loads its content (Material 3's expressive loading indicator). The web deliberately keeps spinners and skeleton pulses instead, under the rule above.

---

## Meeting Room — Dark Theme Conventions

The meeting room has a distinct dark atmosphere regardless of the rest of the app:

### File: `meeting.css`

Shared meeting styles at `components/meeting/meeting.css`:
- `.meet-tile` — base participant tile (position: relative, overflow: hidden)
- `.meet-tile.meet-speaking` — speaking glow via `box-shadow` with `var(--primary)`
- `@keyframes meet-speak-bar` — waveform bar animation
- `@keyframes meet-connecting-spin` — loading spinner
- `.meet-chat-scroll` — chat scrollbar styling

### Rules
- Use `bg-[#0c0c16]/90` or `bg-[#0f0f1c]/98` for dark surfaces — not `bg-background` (which may be light)
- Use `text-white/*` opacity variants for text on dark backgrounds
- Use `border-white/[0.07]` for subtle borders
- `color-mix(in oklab, var(--primary) X%, transparent)` is acceptable inline for dynamic intensity — no Tailwind equivalent exists
- Use `backdrop-blur-xl` / `backdrop-blur-lg` for glass effects
- Keep `style={{}}` for: `color-mix` backgrounds/borders, palette-based colors, computed dimensions (avatarPx), and `isSpeaking` waveform animation delays
- Convert everything else to Tailwind classes

### CtrlBtn convention (ControlsBar)
`ControlsBar` is the **desktop** bar; below the breakpoint the meeting draws `MeetingControlsPill`
instead. `btnIconCn(active, danger, ptt)` therefore carries one size, not a phone branch:
```tsx
function btnIconCn(active = false, danger = false, ptt = false) {
  return cn(
    'flex items-center justify-center shrink-0 border-none cursor-pointer transition-[background,color] duration-150',
    'h-11 w-11 rounded-xl',
    ptt
      ? 'meet-ptt-btn'
      : danger
        ? 'bg-[var(--meet-btn-alert-bg)] text-[var(--meet-btn-alert-fg)] hover:bg-[var(--meet-btn-alert-hover)]'
        : active
          ? 'bg-[var(--meet-btn-muted-bg)] text-[var(--meet-btn-muted-fg)] hover:bg-[var(--meet-btn-muted-hover)]'
          : 'bg-[var(--meet-control)] text-[var(--meet-control-fg)] hover:bg-[var(--meet-control-hover)]',
  )
}
```

## Mobile detection

One breakpoint: `MOBILE_BREAKPOINT_PX` (1024, Tailwind `lg`) in `src/lib/use-is-mobile.ts`. Render-time branches use `useIsMobile()`; effects and event handlers use `isMobileViewport()`. CSS uses `lg:` / `max-lg:` for the same line. No component defines its own `matchMedia` width check.

## Phone meeting chat

Below 1024px the in-call chat is a bottom sheet over the live call, not a full-screen surface.
`BedrudSheet` (`components/ui/BedrudSheet.tsx`) is the app's only bottom sheet; it is built on vaul
and fixes the corner (`rounded-t-3xl`), the container (`--meet-sidebar`), the handle, the bottom
safe-area inset and the gutter. Do not add a second sheet primitive, and do not turn those five into
props.

Two heights: half the visible viewport on open, and `--meet-sheet-max-height` when expanded — the
visible viewport minus 12px and the top safe-area inset. It expands on a drag up, on a handle tap,
and when the visible viewport shrinks far enough to be a keyboard (`components/ui/sheetKeyboard.ts`).
A drag below half dismisses. The drag itself is vaul's and is not reimplemented; there is no
TypeScript copy of the height, because the stylesheet is the one that draws with it.

Two things about vaul are easy to get wrong, and neither fails loudly:

- The sheet's height is **set**, not capped. vaul measures its fractional snap points against the
  content's own height, so `max-h` alone leaves the sheet as tall as its content and slides most of
  it off the bottom of the screen.
- `--snap-point-height` is **how far vaul has slid the sheet down**, not the height that is showing.
  It is `0` when the sheet is fully open. The body subtracts it rather than using it as a height, so
  that the composer stays inside the visible band at every height instead of below the fold.

The handle tap is ours, not vaul's. vaul's own handle closes the sheet when tapped at the last snap
point rather than stepping back down, so `BedrudSheet` passes `preventCycle` and decides where the
tap lands in `components/ui/sheetSnapPoints.ts`.

`meeting.css` selects on `[data-chat-overlay="true"]` and `[data-elevated-chat="true"]` **without an
element qualifier**, because vaul renders a `div` where the desktop panel renders an `aside`.
Re-adding `aside` to those selectors silently breaks chat's text colours on the sheet;
`chatMarkers.test.ts` guards it.

Chat carries no meeting controls of its own. The strip of mic, deafen and participant count that
used to sit inside it existed only because the surface hid the whole call. The meeting's own
top-right cluster stays visible behind the sheet instead; only the controls bar beneath it hides.

## Phone meeting controls

Below the breakpoint, `ControlsBar` renders `MeetingControlsPill` instead of the desktop bar. One
surface anchored to the bottom: a handle labelled "More options", then the controls row. The handle
opens `MeetingOptionsSheet`, an ordinary `BedrudSheet` titled "More options".

Five controls, in Android's order: camera, screen share, mic pill, chat, leave. Chat has no
top-right toggle on a phone — the pill is its only entry point.

Four things are easy to get wrong:

- **The options are a sheet, and the pill is controls only.** They used to unfold out of the pill.
  Android reversed that in bedrud-android#262 because the grown pill read as a custom surface beside
  every other sheet, and the web followed. Do not grow the pill again, and do not copy the call
  controls into the sheet: two copies of the same buttons at two elevations was the original bug.
- **Only the bar element branches on `useIsMobile()`, never the whole component.** The settings and
  app-gallery dialogs render after it and are reached from both surfaces; an early return for the
  phone silently makes those rows do nothing.
- **Scrim, drag-down and Escape are the sheet's.** The pill carries no gesture or overlay of its own;
  `controlsPill.test.ts` fails if one comes back.
- **Audio devices are rows, not a second surface.** Microphones, speakers and noise modes are
  sheet rows with a check on the active one. They used to be a full-screen dialog over the call.

The row list is pure and lives in `meetingOptionRows.ts`; icons come from `meetingOptionIcon` in
`MeetingOptionsSheet.tsx`, which the desktop `⋯` menu shares. Fixed row ids are a union, so adding
one fails the type check at the icon map until it is given an icon. Device rows carry their device
id after a `microphone:` / `speaker:` / `noise:` prefix.

**Both surfaces read one row list, so a new row appears in the desktop `⋯` menu too.** If the
desktop already reaches it another way — its own bar button, the header, the left chrome, the audio
menu — add it to `isPhoneOnlyRow` in `meetingOptionRows.ts`, beside the four rows already there.
`meetingOptionRows.test.ts` pins the desktop menu to exactly the rows it carried before the pill.

## Phone settings

Phone settings live on one scrolling page at `/settings`, one section per panel, each anchored by its route segment so `/settings/audio` and `/settings#audio` reach the same section. The sub-routes carry only their document title. Desktop settings stay at `/dashboard/settings`, and each route redirects the other's visitors. Section headers are `text-xs font-semibold uppercase tracking-wide text-primary`, the web reading of Android's `labelLarge` in the primary colour.

Both settings pages end with `OpenSourceLicensesLink`, the web's reading of Android's "Open-source licenses" row. It opens `/third-party-licenses.txt`, which only the production build writes (`thirdPartyLicenses` in `vite.config.ts`, formatted by `src/lib/third-party-licenses.ts`), so under the dev server the link answers 404. The bundler lists every package in the browser build by itself; what it cannot see is added by hand from `apps/web/licenses/`, exactly as each project publishes its licence. That is the Shabnam font in `public/fonts` and the vendored Excalidraw tree. A new font or vendored tree adds its licence file there.

## Phone dashboard

`/dashboard` is one list at every width. The quick-join bar is always visible and resolves its field through `parseJoinInput` in `src/lib/join-input.ts`, which accepts a full meeting URL, a bare `/m/` or `/c/` path, or a plain room name, and returns null for anything else. It leads with a link icon, not a magnifier, because it joins the room it names and filters nothing. The "New room" button beside it is desktop-only; phones create from the floating button in `MobileBottomNav`.

Two filter chips, All and My Rooms, replace the tabs the page used to carry. `FilterChip` wears `badgeVariants` with `shape: 'chip'` so the chip corner stays single-sourced. Under All the list holds server rooms and rooms known only from this device's history, merged and ordered by `mergeDashboardRooms` in `src/lib/dashboard-room-list.ts`; under My Rooms it holds server rooms only. `RoomCard` renders both kinds: a locally known room has no capacity, visibility or capability row, and carries Remove where an owned room carries Settings and Delete.

A server room is dated by its own `lastActivityAt`, which the server stamps on every participant's join, and falls back to this device's visit only when the server reports none or something that does not parse. Local history only knows this device's visits, so a room somebody else used minutes ago would otherwise sit below one opened here weeks ago. Both chips order by that date, rooms nothing can date last in server order, so the order agrees with the time each card prints. The "time ago" labels on room cards, the home page's recent rooms, the admin tables and chat messages go through `timeAgo` in `src/lib/time-ago.ts`; the admin queue's oldest-job age counts seconds and keeps its own label.

The admin tree has no phone layout, so `MobileBottomNav` deliberately has no Admin tab even though the Android client shows one.

## Do / Don't

**Do:**
- Use CSS variable tokens for all structural colors
- Use `bg-primary` for all primary actions and logo marks
- Use `font-mono` for room names, codes, and URL prefixes
- Keep pages left-aligned with a single action in focus
- Show one subtle background glow per full-page route
- Parse error JSON before showing it in the UI
- Use shadcn wrappers (`Button`, `Input`, `Label`, `Dialog`, etc.) over raw HTML
- Use `cn()` from `@/lib/utils` for dynamic className composition
- Import shadcn components from `@/components/ui/` and local utils from `#/lib/`

**Don't:**
- Use `linear-gradient(135deg, #6366f1 ...)` for buttons, backgrounds, or text
- Use aurora mesh, animated blobs, or grid overlays
- Use gradient text (`bg-clip-text text-transparent`)
- Center content vertically in the middle of the screen with nothing around it
- Hardcode hex colors for structural UI
- Add decorative elements that compete with the primary action
- Show raw JSON error strings to users
- Use inline `style={}` for static values — use Tailwind classes instead
