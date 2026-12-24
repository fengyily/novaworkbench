# NovaWorkbench design system — "Ink Console"

The frontend used to be several design languages at once: a light Tailwind
default palette, hardcoded dark log panels inside it, ~20 font sizes, 38 radii
and eleven independent status palettes. This document describes the single
language the app now speaks.

## 1. Where things live

| Concern | File |
|---|---|
| Colour + scale tokens (only place a colour literal may appear) | `frontend/src/styles/tokens.css` |
| Shared component classes (btn / form / panel / badge / page template) | `frontend/src/index.css` |
| Theme state (storage, DOM, notification) | `frontend/src/utils/theme.ts` |
| Domain status → tone | `frontend/src/utils/statusTone.ts` |
| One-off token migration codemod | `scripts/ui-redesign/tokenize-css.mjs` |

`index.css` starts with `@import './styles/tokens.css';` — tokens must load
first. Component classes stay in `index.css` because the ui-audit gate treats
"defined in index.css" as the definition of a shared class.

## 2. Theme

Dark is the default (`data-theme="dark"` on `<html>`); light is
`data-theme="light"`. The preference is stored in `localStorage['nova_theme']`
and resolved by an inline script in `frontend/index.html` **before** any
stylesheet loads, so the first paint is already correct.

A theme is nothing but a second set of token values. Component and page CSS
must never contain a colour literal — write `var(--surface)`, not `#101A2B` —
so the two themes cost O(tokens), not O(css lines).

`setTheme()` dispatches a `nova:themechange` event; `subscribeTheme()` lets
theme-dependent renderers (Mermaid) re-render.

## 3. Palette

| Role | Token | Dark | Light |
|---|---|---|---|
| Canvas | `--canvas` | `#0B1220` | `#F3F5F9` |
| Surface | `--surface` | `#101A2B` | `#FFFFFF` |
| Raised / header | `--surface-2` | `#16223A` | `#F8FAFC` |
| Hairline | `--line` / `--line-strong` | `#22314C` / `#33456A` | `#DDE3ED` / `#C3CCDA` |
| Text | `--text-1` / `--text-2` / `--text-3` | `#E8EEF7` / `#A3B1C6` / `#7C8CA6` | `#0F1A2C` / `#475569` / `#64748B` |
| Brand | `--brand` (+ `-hover` `-deep` `-soft` `-on`) | `#4DA3FF` | `#1F6FEB` |
| Live (amber) | `--tone-live*` | `#F5A524` | `#B45309` |
| Result | `--tone-ok*` / `--tone-bad*` | `#34D399` / `#F87171` | `#047857` / `#DC2626` |
| Aux (logs only) | `--aux-violet` / `--aux-teal` | `#A78BFA` / `#2DD4BF` | `#6D28D9` / `#0F766E` |

Log / code surfaces use `--well` in **both** themes — a light app with a dark
panel inside it is exactly the split this system removes.

Every text/background pair is ≥ WCAG AA (4.5:1); the muted step is only used
for structure labels, never for body copy.

## 4. Scale

- Type: 8 sizes (`--fs-micro` 11 → `--fs-2xl` 32), 3 weights (400/500/600).
- Fonts: `IBM Plex Sans` / `IBM Plex Mono` (self-hosted, latin subset,
  `font-display: swap`); CJK falls back to the system stack in `--font-sans`.
- Radius: 4 steps (`--radius-xs` … `--radius-xl`).
- Spacing: `--sp-1` (4) … `--sp-8` (32).
- Motion: `--motion-fast` (120ms) and `--motion-base` (200ms); both collapse
  to 0 under `prefers-reduced-motion`.
- Layout: `--sidebar-w` 232px (`--sidebar-w-collapsed` 64px between 1024 and
  1279px), `--topbar-h` 48px, `--content-max` 1440px.

## 5. Tone contract

`utils/statusTone.ts` maps every domain status to one of six tones:
`neutral | info | live | warn | ok | bad`. Components render
`<StatusBadge tone=… label=… />` (or the `tone-*` classes).

- A tone decides **colour only**. The label and icon still say what the state
  is, so nothing is lost by collapsing eleven palettes into six.
- `live` is reserved for "an agent is running right now": amber + pulsing dot
  + `.is-live` 2px top line + `LiveIndicator` timer.
- `warn` is the same amber, static: "needs attention, nothing is running"
  (e.g. a sub-task that has not been dispatched yet).
- Legacy `.status-*` classes still exist and are already token-based; new code
  uses tones.

Adopted so far (the contract is exercised, not aspirational):
`StatusBadge` + `statusTone('run', …)` on every scheduled-task badge in
`pages/SchedulesPage.tsx`, `StatusBadge` + `requirementTone(…)` on the
requirement-detail header badge, and `LiveIndicator` on the running-job log
panel. Everything else still renders the legacy `.status-*` badges.

## 6. Page template

```
<Layout>            top bar (theme toggle, language, user) + grouped sidebar
  <PageHeader breadcrumb? eyebrow? title description? meta? actions? />
  <div className="page-body">
    <section className="panel"> <header className="panel-head"> … </section>
  </div>
```

Shared families in `index.css`: `page*`, `panel*`, `data-table`, `badge` /
`tone-*`, `empty`, `skeleton`, `spinner`, `toolbar`, `kbd`, `mono`, `tnum`,
`eyebrow`, `is-live`, `live-indicator`.

## 7. Do / don't

- **Do** write semantic tokens; **don't** write a hex / rgb literal outside
  `tokens.css` (the ui-audit static rules and `tokenize-css.mjs` exist for
  this).
- **Do** keep one status vocabulary (tones); **don't** add a page-private
  status colour.
- **Don't** use gradients, glows, glassmorphism or coloured shadows. Depth
  comes from surface steps and hairlines.
- **Don't** hardcode a dark block: use `--well` so it follows the theme.
- PDF export (`utils/exportDesignPdf.tsx`, `utils/reviewExport.ts`) is
  deliberately **theme independent** and stays light — it builds its own HTML.

## 8. Migration status

Done: token layer + dual theme + theme toggle, full colour tokenization of
every stylesheet and inline style (see `artifacts/ui-redesign/tokenize-report.md`,
0 unmapped literals), shared component layer, tone contract, sidebar groups
and collapsed rail, single layout on the issue-monitor route, Mermaid follows
the theme, fonts.

Still to do: adopting `PageHeader` / `.panel` page by page — `/schedules` is
the first route on `PageHeader`; the other static routes still render their own
header markup —
removing the remaining emoji in chrome positions, and the runtime ui-audit
re-baseline (`R11` computed-style fingerprint).
