# The web panel

The design contract for `admin_listen`: what it is for, what it looks like, and the
rules that keep it that way. Implementation lives in `ui.go`, `templates/` and
`static/app.css`; this file is the thing they are checked against.

## What this panel is for

One operator, checking on a handful of sites. They open it a few times a week,
usually because something looks wrong, and they want the answer in one screen
without reading anything twice.

That is a **diagnostic console**, not an administration suite. Three consequences
shape every decision below.

- **Status before detail.** The first screen answers "is anything broken?". The
  second answers "what happened here?". Nothing else gets a screen.
- **Density over airiness.** Twenty rows on a laptop beats five comfortable cards.
  A row is 34px, not 48.
- **Stability over cleverness.** No layout shift, no spinners, no client state, no
  rows that reorder themselves. A bookmarked URL shows the same thing tomorrow.

It is not a marketing site. Long prose, hero sections and scroll-driven effects
belong on a landing page; a panel someone opens to check a 403 does not have room
for them.

## Rules

Ten rules. Each one exists because of a specific way a panel like this goes wrong.

1. **Every action works without JavaScript.** htmx is a fast path, never the only
   path: anything with an `hx-` attribute also has a real `href` or `action` that
   does the same thing. A panel that stops working when a CDN hiccups or a CSP is
   tight is a panel that fails exactly when it is needed.
2. **No machine strings reach the reader.** An engine error is a sentence with the
   raw payload behind `<details>`. JSON in a table cell is a bug, not a detail.
3. **Colour is never the only signal.** Every status carries a word as well as a
   tone: `failed`, not a red dot.
4. **Numbers carry their window.** A count says what it counts and over what
   period: "12 sent · last 7 days", never a bare `12`.
5. **Time is relative, absolute on demand.** "3 minutes ago" with the exact UTC
   timestamp in `title` and `<time datetime>`.
6. **One page, one question.** If a screen needs a second heading to explain
   itself, the information belongs on another screen.
7. **The URL is the state.** Filters, paging and ranges are query parameters.
   Nothing is remembered in a cookie or in memory.
8. **Empty is not broken.** An empty state says which kind of empty it is and what
   to do next; it never says "no data".
9. **Nothing moves on its own.** No auto-refresh, no timers, no transitions on
   navigation. A quiet 120ms transition on hover and focus, and nothing else.
10. **The panel never shows a secret it does not have to.** Site tokens appear as
    their last four characters. There is no "reveal" in this version.

## The shell

```
┌──────────────────────────────────────────────────────────────┐
│ crawlping   ›  example.com          status →   Sign out       │ 56px
├──────────────────────────────────────────────────────────────┤
│                                                              │
│   page content, max 1120px, 24px gutters                     │
│                                                              │
│                                                              │
│ crawlping 0.3.0 · 2 sites · endpoint api.indexnow.org        │ footer
└──────────────────────────────────────────────────────────────┘
```

- The bar is fixed content, not sticky. A 56px bar that scrolls away costs nothing
  and never covers a row.
- The left segment is the way home: `crawlping` links to the sites page. The
  breadcrumb after it only appears on a site page.
- The right side holds one action. Sign out is a form, not a link, because it
  changes state.
- The footer carries what a reader needs once, not on every glance: version, site
  count, endpoint. It is where the current build puts a version in the header.

## Layout and spacing

A 4px base, and only these steps: **4 8 12 16 24 32 48**. Anything else is a
mistake, not a refinement.

| Use | Value |
|---|---|
| Content max width | 1120px |
| Page gutter | 24px (16px under 640px) |
| Section gap | 32px |
| Table row height | 34px |
| Table cell padding | 8px 12px |
| Bar height | 56px |
| Control height | 40px |
| Focus ring | 2px, offset 2px |

Tables are full-bleed inside the content width. Prose blocks (empty states,
notices) cap at 68 characters.

## Type

One family: the system UI stack. No webfont — a panel that needs a network fetch
to look right is slower than the answer it is delivering.

| Token | Size / line | Use |
|---|---|---|
| `--t-h1` | 21px / 1.3 | the page's subject: a hostname |
| `--t-h2` | 17px / 1.35 | a section inside a page (rare) |
| `--t-body` | 15px / 1.5 | body, table cells |
| `--t-meta` | 13px / 1.45 | secondary cells, captions, timestamps |
| `--t-label` | 12px / 1.3 | table headers, uppercase, letterspaced 0.04em |

- Numbers use `font-variant-numeric: tabular-nums` so a column of counts lines up.
- Hostnames, URLs, keys and tokens use the mono stack.
- Weights: 400 and 600 only. There is no 500 and no 700.

## Colour

Two first-class themes, chosen by `prefers-color-scheme`, with no in-app toggle: a
toggle is state, and the operating system already has one.

Text contrast is verified, not eyeballed — every pair below is ≥ 4.5:1, and every
interactive boundary is ≥ 3:1. A test reads these tokens out of `app.css` and
recomputes the ratios, so a later "nicer" hex that fails is a red build.

| Token | Light | Dark | Pairs against |
|---|---|---|---|
| `--bg` | `#f6f7f9` | `#0d0f13` | — |
| `--panel` | `#ffffff` | `#14171d` | — |
| `--text` | `#171a21` | `#e7eaef` | 17.4 / 14.9 on panel |
| `--muted` | `#5c6675` | `#9aa4b2` | 5.8 / 7.1 on panel |
| `--accent` | `#1f5fd0` | `#7aa7ff` | 5.8 / 7.5 on panel |
| `--ok` | `#067647` | `#5ed6a4` | 5.7 / 9.9 on panel |
| `--warn` | `#a15c07` | `#f0c05a` | 5.2 / 10.6 on panel |
| `--bad` | `#b42318` | `#ff8b80` | 6.6 / 7.9 on panel |
| `--line` | `#e3e6ec` | `#242936` | hairline only, 1.25 |
| `--line-strong` | `#7d8695` | `#5d6678` | 3.7 / 3.1 — inputs, focus |
| `--raise` | `#eef2fb` | `#181c24` | row hover |

`--line` is decoration: a row separator, a table rule. Anything a reader must
distinguish to *operate* it — an input border, a focus ring — uses
`--line-strong` or `--accent`, because 1.25:1 is invisible to a lot of eyes.

Tone words, used verbatim as both the label and the colour choice:

| Tone | Words | Meaning |
|---|---|---|
| neutral | `pending`, `never` | nothing is known yet |
| ok | `verified`, `200`, `202` | the engine accepted it |
| warn | `429`, `503`, `skipped` | a limit, not a fault |
| bad | `failed`, `403`, `400`, `422` | something has to be fixed |

## Components

**Status pill.** Lowercase word, 12px, 1px border in the tone colour, no fill. A
filled pill at this size reads as a button.

**Column widths are declared, not measured.** Every table carries a `<colgroup>`
with a width for each column that holds variable content, and the host or URL
column takes what is left. Left to itself a table sizes columns to their widest
cell, so one long detail line pushes every other column right — which is exactly
what the first draft of this panel did.

**A cell's text is one clause.** A reason under a status is at most about six
words (`serves a page, not the key`, `throttled · retry in 60s`). Anything longer
belongs in `<details>`, not in the cell, because the alternative is a table whose
row heights differ and whose columns move. This is the rule that keeps the table
still; the mockup broke twice before it was believed.

**Table.** No zebra striping — at 34px rows the stripes are louder than the data.
Hairline `--line` under each row, `--raise` on hover, header row in `--t-label`
with `--muted`. Column widths are fixed for anything with variable content (time,
status, token) so a reload never shifts a column.

**Notice.** One sentence, an optional action link, a left border in the tone
colour. Used for "the ledger is off", "this host is not configured", and the
summary strip when something needs attention.

**Empty state.** Unboxed: a 15px bold line and one muted sentence under it, no
border. That is deliberate — notices are the only boxed messages in the panel, so
a box always means "the system is telling you something", and an empty list is
not the system talking. Three
distinct ones, and they are not interchangeable:

| Situation | Copy |
|---|---|
| No submission ever recorded | "Nothing submitted from this instance yet. Send a URL with `/submit` and it appears here." |
| Ledger disabled | "History is off. Set `db_path` in the config to record what is sent." |
| Filter matched nothing | "No submissions match this filter." + a link to clear it |

**Field.** Label above the input, 40px control, `--line-strong` border,
`--accent` ring on focus. Never a placeholder in place of a label — with one
exception: a search field inside a toolbar, where a label above it would break the
row. It carries `aria-label` instead, so it is still named for a screen reader.

**Button.** 40px, 8px radius, one primary per screen. Danger actions are text
buttons next to the thing they affect, and they always confirm on a page of their
own — a modal cannot be bookmarked, cannot be read by a screen reader reliably,
and cannot be reached without JavaScript.

**`<details>` for raw payloads.** Native, keyboard-accessible, no JavaScript,
collapsed by default. This is where an engine's JSON goes.

## Screens

### Login

One field, one button, 22rem wide, vertically centred. No product tour, no
"forgot password" — the password is set from a shell, and the page says so when
none is set:

```
no password is set yet
run: crawlping admin set-password -config config.yaml
```

A wrong password re-renders the same page with one line: `wrong password`. It does
not say how wrong, and it does not echo the attempt.

### Sites — "is anything broken?"

```
Sites                                    2 sites · 1 needs attention

┌────────────────────────────────────────────────────────────────────┐
│ HOST              KEY        SENT        LAST ENGINE      TOKEN    │
├────────────────────────────────────────────────────────────────────┤
│ example.com       verified   12 · 7d     202 · 3m ago     •••8493  │
│ shop.example.org  failed     0 · 7d      never            •••1c07  │
│                   key file is a page, not a key file               │
└────────────────────────────────────────────────────────────────────┘
```

- Sorted by hostname, and it stays that way. A list that reorders itself is a list
  you have to re-read; attention is carried by the summary strip, the tone of the
  `KEY` pill and, for a failing row, a 2px `--bad` left border.
- `KEY` is the key state; `LAST ENGINE` is the last submission's outcome. They are
  two different failures and are never merged into one column: a failed key means
  nothing will work, while a `403` on a `verified` key means the engine's own fetch
  was blocked.
- `SENT` shows a count and its window. A bare `12` invites the question "since
  when?" and answers it wrong.
- `TOKEN` is the mask, and it is the column that matches a row to a Worker's env.
- Future actions live in the site page, not here: a row is a link, and a table of
  buttons is a table you misclick.

### Site — "what happened here?"

```
crawlping › example.com

example.com                              verified · last checked 3m ago
key    https://example.com/<key>.txt     covers /
token  •••8493

[ 24h  7d  30d  all ]   [ all  failures ]   [ search url… ]

┌────────────────────────────────────────────────────────────────────┐
│ WHEN           URL                          RESULT      FROM       │
├────────────────────────────────────────────────────────────────────┤
│ 3m ago         https://example.com/pricing  202        172.71…    │
│ 2h ago         https://example.com/blog/…   403 rejected 172.69…   │
└────────────────────────────────────────────────────────────────────┘
                                          older →
```

- The header block answers the three questions a submission depends on: is the key
  good, where is it served from (and therefore what it covers), and which token is
  this. `covers /` matters because a key in a subdirectory silently refuses every
  URL outside it.
- The toolbar is three plain links and one form. Each sets a query parameter; the
  page renders what the URL says.
- `RESULT` is the tone word plus the reason when the engine gave one, with the raw
  payload in `<details>`.
- `older →` is a link with `?before=`, so paging works without JavaScript and a
  page of history can be bookmarked.

### Errors

`404`, `403` and `500` render inside the same shell, with one sentence and a link
back to the sites page. A bare `404 page not found` in a panel looks like the panel
is broken.

## Narrow screens

Under 720px a table becomes stacked rows: `display: block` on the table elements,
the header row hidden, and each cell prefixed from its `data-label` in `--t-label`.
That is CSS only — no JavaScript, no second rendering path, no horizontal scroll.
A row that needs attention moves its 2px `--bad` border from the first cell to the
whole row, because the left edge is now the row's edge.

Verified at 390px. The panel is not *designed* for a phone — it is designed so
that a phone is not broken.

## Interaction

- **Focus** is always visible: 2px `--accent`, 2px offset. Keyboard order follows
  reading order. A skip link is the first focusable element.
- **Motion** is a 120ms ease-out on colour and border only, suppressed under
  `prefers-reduced-motion`. No transform, no scale, no page transitions.
- **htmx** is used where it removes a round trip that hurts — paging, filtering,
  the confirm flows when they arrive — and never where it would hide the fact that
  the page changed. Its three eval-based features stay unused; a test enforces it.
- **Loading** is the browser's own. No skeleton screens: on a localhost-bound panel
  the skeleton is on screen for less time than it takes to read.

## Copy

Sentence case everywhere, including headings and buttons. No exclamation marks,
no "Oops", no "successfully". A failure says what happened and what to do; it does
not apologise. Status words are one closed vocabulary — `pending`, `verified`,
`failed`, `accepted`, `rejected`, `skipped` — and the same word appears in the
panel, the API's `reason` and the log line.

## Checked by tests

Design rules that are not enforced are decoration. These are:

| Rule | Where it is checked |
|---|---|
| No `unsafe-eval`, no eval-based htmx feature | `TestAdminTemplatesAvoidEveryEvalFeature` |
| Contrast of every token pair ≥ 4.5, boundaries ≥ 3.0 | `TestAdminPaletteHasContrast` |
| Every `hx-` element has an `href` or `action` fallback | `TestAdminHTMXHasANoScriptFallback` |
| No raw JSON rendered into a page | `TestAdminHumanisesEngineDetail` |
| Every page carries the CSP | `TestAdminPagesCarryAStrictCSP` |

## Deliberately out

Charts and sparklines, an in-app theme toggle, cross-site search, browser
notifications, a dark-only mode, multi-user accounts, and any client-side
framework. Each one is a real thing that would make this panel heavier without
making the answer arrive sooner. Adding one means arguing with this paragraph
first.
