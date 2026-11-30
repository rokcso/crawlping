# The web panel

The design contract for `admin_listen`: what it is for, what it looks like, and the
rules that keep it that way. Implementation lives in `ui.go`, `templates/` and
`static/`; this file is what they are checked against.

The visual system is derived from [`DESIGN-vercel.md`](DESIGN-vercel.md) — the
Geist system as read off Vercel's own pages. That document is the reference, not
the contract: it describes a marketing site, and a panel someone opens to check a
`403` has different obligations. What was taken, what was left, and why is in the
next section, because a divergence someone cannot explain is a divergence someone
will "fix" later.

## What this panel is for

One operator, checking on a handful of sites. They open it a few times a week,
usually because something looks wrong, and they want the answer in one screen
without reading anything twice.

That is a **diagnostic console**, not an administration suite. Three consequences
shape every decision below.

- **Status before detail.** The first screen answers "is anything broken?". The
  second answers "what happened here?". Nothing else gets a screen.
- **Density over airiness.** Twenty rows on a laptop beats five comfortable cards.
  The reference's own table type is 14px, and this panel uses it: denser than the
  15px a prose-first page would pick.
- **Stability over cleverness.** No layout shift, no spinners, no client state, no
  rows that reorder themselves. A bookmarked URL shows the same thing tomorrow.

## From the reference, and what changed

### Taken as-is

- **The ink ladder.** One near-black carries headings, primary actions and body,
  and steps down: `ink → body → mute → faint`. No chromatic chrome.
- **Hairline-first depth.** A 1px border defines a surface; shadows are a last
  resort. The panel uses no shadow at all.
- **Tight display tracking.** Large type is tracked negative (`-0.4px` at heading
  scale), body type is neutral. This is most of what makes the system recognisable.
- **Mono uppercase eyebrows.** Geist Mono, 12px, uppercase, letter-spaced — used
  here for table headers and section labels, i.e. exactly where the reference uses
  them: as a spec sheet.
- **The spacing scale.** 4 → 8 → 12 → 16 → 24 → 32 → 40 → 64.
- **The radius language.** 6px for functional chrome, 12px for cards, full pills
  for status. Restricted to those three.
- **No second decorative system.** There is no gradient here at all, which is the
  reference's own rule applied one step further.

### Left behind

| Reference | Why not here |
|---|---|
| Mesh gradient, hero band, CTA band | Decoration for a first impression; this page has no first impression to make |
| Logo strip, category pills, pricing cards | Not this product |
| 100px marketing pills | The reference's own rule: pills for marketing CTAs, 6px squares for app chrome. This is app chrome, so every button is 6px |
| 96px and 128px section rhythm | A panel's sections are 32px apart; 128px of air is a scroll |
| 1200px container | 1120px, because the content is tables, not centred prose |

### Changed, with the reason

**Two reference colours are one step darker.** `--link` and `--error` both clear
4.5:1 on white and both fail on the reference's own `#fafafa` canvas (4.36 and
4.34), which is the surface this panel actually paints on. `#0064dd` and
`#e00000` clear both. The contrast test caught this the first time it ran, which
is the argument for having it.

**The link blue is one step darker.** The reference's `#0070f3` measures 4.55:1
on white and **4.36:1 on its own `#fafafa` canvas** — it does not clear 4.5 on the
surface it is actually used on. `#0064dd` clears both. The contrast test caught
this the first time it ran, which is the argument for having it.

**Success is ink, not blue.** The reference maps success onto the link blue. In a
status column that collides with every link on the page, and a `verified` badge
that looks like a hyperlink is worse than no badge. So: healthy is plain `ink`,
unknown is `mute`, and colour appears only when something is wrong — `error` for a
failure, `warning` for a limit. The scan becomes "nothing coloured means fine",
which is the scan an operator actually performs.

**Input borders are darker than the hairline.** `--hairline` (#ebebeb on white) is
1.25:1. That is fine for a table rule and not fine for the boundary of a control,
where WCAG 1.4.11 asks for 3:1. Inputs get `#d4d4d4` and a 2px `#0070f3` focus
ring at 4.6:1. This is a knowing trade rather than an oversight: the alternative
is either a heavy `#949494` border that abandons the reference's restraint, or a
silently inaccessible form. If strict compliance is ever wanted, the lever is
`--control-line` and it is one token.

**The fonts are self-hosted.** The reference says Inter substitutes for Geist.
Inter does not have Geist's tracking, and the tracking is the identity — so Geist
Sans and Geist Mono are shipped as variable woff2 in `static/fonts/` (140 KB for
both, SIL OFL 1.1, licence alongside them). The panel still needs no network fetch,
which was the reason to avoid a webfont in the first place.

**Dark mode is derived, not quoted.** The reference documents a light system. The
dark theme walks the same ladder downwards and is marked as derived so nobody goes
looking for it in the reference.

## Rules

Ten rules. Each one exists because of a specific way a panel like this goes wrong.

1. **Every action works without JavaScript.** htmx is a fast path, never the only
   path: anything with an `hx-` attribute also has a real `href` or `action`.
2. **No machine strings reach the reader.** An engine error is a sentence with the
   raw payload behind `<details>`. JSON in a table cell is a bug.
3. **Colour is never the only signal.** Every status carries a word as well as a
   tone: `failed`, not a red dot.
4. **Numbers carry their window.** "12 sent · 7d", never a bare `12`.
5. **Time is relative, absolute on demand** — in `title` and `<time datetime>`.
6. **One page, one question.**
7. **The URL is the state.** Filters, paging, ranges are query parameters.
8. **Empty is not broken.** An empty state says which empty it is.
9. **Nothing moves on its own.** No auto-refresh, no timers, no page transitions.
10. **The panel never shows a secret it does not have to.** Tokens are their last
    four characters, and there is no "reveal" in this version.

## Tokens

### Colour

Every value below is measured, not eyeballed. `TestAdminPaletteHasContrast`
recomputes the ratios from `static/app.css`, so a later "nicer" hex that fails is a
red build rather than a slow drift.

| Token | Light | Dark | Light on panel / canvas | Dark on panel / canvas |
|---|---|---|---|---|
| `--canvas` | `#fafafa` | `#000000` | — | — |
| `--panel` | `#ffffff` | `#0a0a0a` | — | — |
| `--ink` | `#171717` | `#ededed` | 17.93 / 16.60 | 16.91 / 18.04 |
| `--body` | `#4d4d4d` | `#a1a1a1` | 8.45 / 7.92 | 7.66 / 8.13 |
| `--mute` | `#707070` | `#8f8f8f` | 4.95 / 4.74 | 6.12 / 6.49 |
| `--link` | `#0064dd` | `#52a8ff` | 5.43 / 5.20 | 7.92 / 8.40 |
| `--error` | `#e00000` | `#ff6166` | 5.04 / 4.83 | 6.74 / 7.16 |
| `--warning` | `#ab570a` | `#f5a623` | 5.12 / 4.80 | 9.77 / 10.38 |
| `--hairline` | `#ebebeb` | `#1f1f1f` | 1.19 — **decoration only** | 1.20 — same |
| `--control-line` | `#d4d4d4` | `#3f3f3f` | 1.48 | 1.85 |
| `--raise` | `#f5f5f5` | `#141414` | 1.09 — hover tint | 1.07 |

`--mute` is the one grey that had to move. The reference's `#8f8f8f` measures
**3.23:1** on white, which is fine for a caption nobody has to read and not fine
for a timestamp in a table — and this panel's metadata is exactly that. It is
darkened to `#707070`, which clears 4.5 on both surfaces and is still a distinct
third tier. The dark theme keeps the reference value, which already measures 6.1.

`--hairline` never bounds a control; `--control-line` does. Neither reaches 3:1 —
see the note above for why that is a documented trade and where the lever is.

### Type

Geist Sans for everything, Geist Mono for anything a machine produced or a machine
will consume: hostnames, URLs, keys, tokens, code, and the uppercase eyebrows.

| Token | Size / line / tracking | Weight | Use |
|---|---|---|---|
| `--t-h1` | 20 / 28 / -0.4px | 600 | the page's subject: a hostname |
| `--t-h2` | 16 / 24 / -0.32px | 600 | a section inside a page |
| `--t-body` | 14 / 20 / 0 | 400 | body, table cells |
| `--t-meta` | 12 / 16 / 0 | 400 | timestamps, secondary cells |
| `--t-eyebrow` | 12 / 16 / 0.04em, mono, uppercase | 500 | table headers, section labels |
| `--t-code` | 13 / 20 / 0 | 400 | URLs, hosts, keys, tokens |
| `--t-button` | 14 / 20 / 0 | 500 | buttons, nav |

Weights are 400, 500 and 600 only — the reference's binary-plus-label scheme. No
italic, no 700. Numbers use `font-variant-numeric: tabular-nums`.

### Space, radius, borders

| | Values |
|---|---|
| Space | 4 · 8 · 12 · 16 · 24 · 32 · 40 · 64 |
| Radius | `--r-sm` 6px (inputs, buttons, pills' neighbours) · `--r-md` 12px (cards, panels) · `--r-full` 999px (status pills) |
| Border | always 1px, never 2px except the focus ring |

| Use | Value |
|---|---|
| Content max width | 1120px |
| Page gutter | 24px (16px under 640px) |
| Section gap | 32px |
| Table row height | 32px |
| Table cell padding | 6px 12px |
| Bar height | 56px |
| Control height | 32px dense · 40px forms |
| Focus ring | 2px `--link`, offset 2px |

## The shell

```
┌──────────────────────────────────────────────────────────────┐
│ crawlping   ›  example.com          status →   Sign out       │ 56px
├──────────────────────────────────────────────────────────────┤
│   page content, max 1120px, 24px gutters                     │
│ crawlping 0.3.0 · 2 sites · endpoint api.indexnow.org        │ footer
└──────────────────────────────────────────────────────────────┘
```

The bar is not sticky. The left segment is the way home. The right holds one
action, and it is a form because signing out changes state. The footer carries what
a reader needs once — version, site count, endpoint — not on every glance.

## Components

**Eyebrow.** `--t-eyebrow`, `--mute`, uppercase. Table headers are eyebrows; so is
any label above a group. This is the reference's most transferable idea: it turns a
row of column names into a spec sheet.

**Table.** No zebra striping: at 32px rows the stripes are louder than the data.
1px `--hairline` under each row, `--raise` on hover. **Column widths are declared**
in a `<colgroup>`; left to itself a table sizes a column to its widest cell, and
one long detail line then pushes every other column right — which is what the first
draft of this panel did. A row that needs attention carries a 2px `--error` inset
on its left edge.

**A cell's text is one clause.** A reason under a status is at most about six words
(`serves a page, not the key`, `throttled · retry in 60s`). Anything longer belongs
in `<details>`. This is the rule that keeps row heights uniform, and therefore the
rule that keeps the table still.

**Status pill.** `--t-eyebrow`, 1px border in the tone colour, no fill, `--r-full`.
A filled pill at this size reads as a button.

**Notice.** One sentence, an optional action, a 2px left border in the tone colour,
on `--panel` with `--r-md`. The only boxed message in the panel.

**Empty state.** Unboxed: a 14px 600 line, one `--body` sentence under it, no
border. Deliberate — since notices are the only boxes, a box always means the system
is talking, and an empty list is not the system talking.

**Button.** `--r-sm`, `--t-button`, 32px dense / 40px in forms. Primary is `--ink`
fill with white text; secondary is `--panel` with `--control-line`. One primary per
screen. Nothing on this panel is a pill: pills are the reference's marketing shape.

**Field.** Label above in `--t-meta`/`--body`, 40px control, `--control-line`,
`--r-sm`, `--panel` fill, 2px `--link` ring on focus. Never a placeholder instead of
a label — except a search field in a toolbar, where a label above would break the
row; it gets `aria-label` instead.

**`<details>` for raw payloads.** Native, keyboard-accessible, collapsed.

## Screens

### Login

One field, one button, 22rem, centred. No tour, no "forgot password" — the password
is set from a shell, and the page says so when none is set. A wrong password
re-renders with one line, `wrong password`, and never echoes the attempt.

### Sites — "is anything broken?"

```
Sites                                    2 sites · 1 needs attention

HOST                KEY             SENT      LAST ENGINE     TOKEN
example.com         verified        12 · 7d   202 · 3m ago    •••8493
shop.example.org    failed          0 · 7d    never           •••1c07
                    serves a page, not the key
```

- Sorted by hostname, permanently. A list that reorders itself is a list you have to
  re-read; attention is carried by the summary line, the tone of `KEY`, and the
  failed row's left edge.
- `KEY` is the key state; `LAST ENGINE` is the last submission's outcome. Two
  different failures, never merged: a bad key means nothing will work, while a
  `403` on a `verified` key means the engine's own fetch was blocked.
- `SENT` carries its window.
- Rows are links; actions live on the site page, because a table of buttons is a
  table you misclick.

### Site — "what happened here?"

```
crawlping › example.com

example.com                        verified · last checked 3m ago

KEY FILE   https://example.com/<key>.txt
COVERS     / — every path on this host
TOKEN      •••8493

[ 24h 7d 30d all ]  [ all failures ]  [ search url… ]

WHEN      URL                            RESULT                FROM
3m ago    https://example.com/pricing     202                  172.71.154.89
2h ago    https://example.com/blog/…      403 key rejected      172.69.23.129
5h ago    https://example.com/changelog   429 throttled · 60s   162.158.167.92
                                                    older →
```

- The header block answers the three things a submission depends on: is the key
  good, where is it served from (and therefore what it covers), and which token is
  this. `COVERS` matters because a key in a subdirectory silently refuses every URL
  outside it.
- The toolbar is three links and one form; each sets a query parameter.
- `older →` is `?before=`, so paging works without JavaScript and is bookmarkable.

### Errors

404, 403 and 500 render in the same shell: one 600 line, one `--body` sentence, one
link back. A bare `404 page not found` looks like the panel is broken.

## Interaction

- **Focus** is always visible: 2px `--link`, 2px offset. A skip link is the first
  focusable element. Order follows reading order.
- **Motion** is a 120ms ease-out on colour and border only, suppressed under
  `prefers-reduced-motion`. No transform, no scale, no page transitions.
- **htmx** where it removes a round trip that hurts, never where it hides the fact
  that the page changed. Its three eval-based features stay unused; a test enforces
  it.
- **No skeletons.** On a loopback-bound panel a skeleton is on screen for less time
  than it takes to read.

## Narrow screens

Under 720px a table becomes stacked rows: `display: block`, the header row hidden,
each cell prefixed from `data-label` in `--t-eyebrow`. CSS only — no JavaScript, no
second rendering path, no horizontal scroll. The attention border moves from the
first cell to the whole row. Verified at 390px.

## Copy

Sentence case everywhere, including headings and buttons. No exclamation marks, no
"Oops", no "successfully". A failure says what happened and what to do; it does not
apologise. Status words are one closed vocabulary — `pending`, `verified`, `failed`,
`accepted`, `rejected`, `skipped` — and the same word appears in the panel, the
API's `reason` and the log line.

## Checked by tests

| Rule | Where |
|---|---|
| No `unsafe-eval`, no eval-based htmx feature | `TestAdminTemplatesAvoidEveryEvalFeature` |
| Contrast of every token pair | `TestAdminPaletteHasContrast` |
| Every `hx-` element has a no-JS fallback | `TestAdminHTMXHasANoScriptFallback` |
| Engine detail is humanised, not raw | `TestAdminHumanisesEngineDetail` |
| Every page carries the CSP | `TestAdminPagesCarryAStrictCSP` |

## Deliberately out

Charts and sparklines, an in-app theme toggle, cross-site search, notifications,
multi-user accounts, any client-side framework, and the reference's mesh gradient.
Each would make the panel heavier without making the answer arrive sooner.
