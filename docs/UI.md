# The web panel

A read-only console for one operator: which sites this instance submits, how each
one's key stands, and what it has actually sent. It is opened when something is
wrong, which is the constraint everything below is derived from.

`docs/DESIGN-vercel.md` is kept as a reference for the Geist system the first
version was derived from. This document is the authority; where the two disagree,
this one wins.

## What this panel is for

One question per screen, answered in the first two seconds:

| Page | Question |
| --- | --- |
| Sites | Is anything wrong, and where? |
| Site | What exactly happened here, and when? |
| Login | — |

It is an instrument, not a report. It never mutates: adding sites and rotating
tokens come later, and adding them here first would make every page a form.

## Why the first version was replaced

Not a matter of taste, and not a matter of the palette. The first version was
measured, accessible and correct, and it still read as unfinished. Eight reasons,
each of which is a rule below:

1. **The pages had no shape.** At 1440px a three-row table sat in a 1120px column
   with 400px of dead space under it. The panel's first job is to say whether
   anything is wrong; that was a 12px sentence above a table.
2. **The sites page was a table pretending to be a dashboard.** Key state, last
   engine result and volume are three facts of wildly different importance, and
   all three carried the same visual weight.
3. **`pending` was the loudest word on the page** and it is the least actionable.
   A check that has not finished is not news.
4. **Numbers had no denominators.** "11 · 7d" is a count with no total, no failure
   count and no last success. "Is this getting worse?" was unanswerable, and the
   ledger held every fact needed to answer it.
5. **`0` was printed as a status code.** A fabricated number where the honest
   word is "no answer".
6. **Two segments next to each other both read `all`** — range=all and result=all
   in identical chrome. The labels leaked the query parameters instead of naming
   the operator's choice.
7. **The toolbar did not look like navigation**, and the search field stretched to
   800px to fill space it had no use for.
8. **The site header answered "what is configured" and stopped.** In a product
   whose subject is time, no page had a time axis.

The last one is the whole redesign in one sentence: the panel had a database of
timestamped rows and drew none of it.

## The direction

A **left rail** holding the site list, and a content pane holding instruments:
readouts, a thirty-day activity chart, then the detail table.

The rail is not decoration. With three sites it is the fastest way to switch; with
thirty it is the only way, and the old design needed a trip back to `/admin/sites`
for each one. It also gives every page a left edge, which is what the empty column
was missing.

The visual system is **monochrome, with colour reserved for failure**. Ink is the
interactive colour: links are ink, underlined on hover, and no page has a brand
accent. Success is therefore genuinely quiet — a healthy site is grey, and the only
chromatic pixels on a healthy page are none. That is the scan an operator performs
("nothing coloured means fine"), and it is worth more than any accent colour.

Depth comes from hairlines and one step of surface elevation, never from shadows.

**htmx is gone.** It was 48 KiB of JavaScript for one sign-out button and a
redirect header. Every page is now a plain document with real URLs; filters are
links, sign-out is a form, nothing needs a script, and the strict CSP stays because
it no longer has to be argued for. The panel is HTML and CSS.

## Layout

```
┌──────────────┬────────────────────────────────────────────────┐
│ crawlping    │  docs.example.net                              │
│              │  ● unverified · covers /                         │
│ All sites  3 │  ┌────────┬────────┬────────┬────────┐          │
│ ● docs…   11 │  │SENT 30D│ACCEPTED│REFUSED │LAST OK │          │
│ ● example… 8 │  │   20   │   16   │   4    │ 3d ago │          │
│ ● shop…    4 │  └────────┴────────┴────────┴────────┘          │
│              │  ▁▂▅█▃▁▂ ▆▂▁▄▅▃▂▁ (30 days)                     │
│ ──────────── │  Window 7d   Show failures   [search url…]     │
│ endpoint …   │  ┌────────────────────────────────────────┐    │
│ Sign out     │  │ When  URL                    Result    │    │
└──────────────┴────────────────────────────────────────────────┘
```

- Rail: fixed `248px`, full height, `--panel` against a `--canvas` page, closed by
  a `1px` `--line` border.
- Content: `max-width: 1080px`, padding `32px 40px`, left-aligned in its pane.
- Below `900px` the rail becomes a horizontal strip above the content: brand row,
  then a horizontally scrolling row of site chips. One layout path, no second
  rendering.

## Tokens

Every ratio below was measured against the surface it is painted on, not chosen.
`TestAdminPaletteHasContrast` recomputes all of them from `app.css`.

### Colour

| Token | Light | Dark | Painted on | Light | Dark |
| --- | --- | --- | --- | --- | --- |
| `--canvas` | `#f6f6f7` | `#08080a` | — | | |
| `--panel` | `#ffffff` | `#121215` | — | | |
| `--well` | `#fafafa` | `#17171a` | — | | |
| `--raise` | `#f2f2f3` | `#1c1c20` | — | | |
| `--ink` | `#111113` | `#f5f5f6` | panel / canvas | 18.86 / 17.46 | 17.16 / 18.37 |
| `--body` | `#55555c` | `#a8a8b2` | panel / canvas | 7.39 / 6.85 | 7.93 / 8.49 |
| `--mute` | `#6c6c74` | `#86868f` | panel / canvas | 5.20 / 4.82 | 5.18 / 5.55 |
| `--ok` | `#197a45` | `#56d18d` | panel / canvas | 5.37 / 4.97 | 9.71 / 10.39 |
| `--warn` | `#9a5b06` | `#e3a54e` | panel / canvas | 5.42 / 5.02 | 8.69 / 9.30 |
| `--bad` | `#c81e1e` | `#ff7272` | panel / canvas | 5.74 / 5.31 | 7.04 / 7.53 |
| `--line` | `#e4e4e7` | `#26262b` | decoration | 1.27 | 1.24 |
| `--control` | `#8b8b95` | `#686873` | panel, bounds a control | 3.37 | 3.40 |

Two rules hold this together:

- `--line` is decoration. It separates rows and closes cards, and it must never be
  the only thing bounding a control. `--control` does that, at the 3:1 WCAG asks of
  a control boundary. Keeping them separate is why a dense table can stay quiet
  without making its inputs invisible.
- Colour appears only when something is wrong. `--ok` exists for the key chip and
  for nothing else; an accepted submission is `--mute`, not green.

`--ok` is the one exception worth naming: a verified key is the panel's only good
news, and "verified" in green is the single moment colour is allowed to mean fine.

### Type

| Token | Value | Used for |
| --- | --- | --- |
| `--fs-readout` | `26px/32px` mono 600, `-0.02em` | readout values |
| `--fs-h1` | `19px/26px` sans 600, `-0.015em` | page title, host |
| `--fs-h2` | `14px/20px` sans 600 | card titles, empty-state lead |
| `--fs-body` | `14px/21px` sans 400 | prose, labels, buttons |
| `--fs-small` | `12px/17px` sans 400 | secondary prose, notices |
| `--fs-micro` | `11px/15px` mono 500, uppercase, `0.07em` | eyebrows, column heads |
| `--fs-data` | `13px/18px` mono 400 | every cell that holds data |

Geist Sans and Geist Mono stay self-hosted (variable woff2, SIL OFL 1.1, licence
shipped beside them). Tabular numerals on every number.

### Space, radius

`--s1..--s8` = `4 8 12 16 20 24 32 40`. Radius: `--r-sm 6px` (controls, rail
items), `--r-md 10px` (cards), `--r-lg 14px` (login card only).

No shadows anywhere. Elevation is `--panel` on `--canvas`, plus `--well` for a
table head and `--raise` for a hover.

## Components

Class names are exact; the stylesheet and the templates are one artifact.

| Class | What it is |
| --- | --- |
| `.rail` | the site list: `.rail-brand`, `.rail-nav`, `.rail-item`, `.rail-foot` |
| `.dot` | `6px` status dot, `--ok` / `--warn` / `--bad` / `--line` (idle) |
| `.card` | `--panel`, `1px --line`, `--r-md`, padding `20px` |
| `.readouts` | grid of `.readout`, dividers made by `1px` gaps over `--line` |
| `.chart` | the thirty-day SVG; `.chart-legend` below it |
| `.filters` | `.filter-group` + `.filter-label` + `.chip`; `.search` |
| `.chip` | one filter option, `aria-current="true"` when on |
| `table.data` | dense table: `40px` rows, hairline rows, `--well` head |
| `.status` | mono word, `.status.ok/.warn/.bad/.idle` |
| `.clause` | the humanised reason, `--fs-small` |
| `.notice` | warning block, `--warn` left edge, `--bad` for `.notice.bad` |
| `.empty` | unboxed empty state: `.empty b` + `.empty span` |
| `.btn` | `.btn`, `.btn.ghost`, `.btn.sm` |
| `.key-chip` | dot + state word, used in the site header |
| `.details` | `dl` of configuration facts, inside a `<details>` |

There is no component for the engine's raw payload. The ledger stores the engine's
status and the reason it gave, not the body it returned, so no row can carry a payload
and a style for one would be a component the data cannot reach.

The activity chart is an inline `<svg viewBox="0 0 720 80">`. SVG geometry
attributes are not inline styles, which is why this works under a CSP with no
`'unsafe-inline'`. Each day is one `<rect>` for accepted volume in `--ink` with the
refused portion stacked above it in `--bad`, and a `<title>` child carrying
"14 Nov · 6 accepted · 2 refused" so the chart explains itself on hover without a
line of JavaScript. A day with nothing is a `2px` `--line` stub at the baseline:
zero is a fact, and an absent bar reads as missing data.

Bars are normalised against the busiest day, so the busiest day has to be on the page
as a number: the legend carries `busiest day 4 · thirty days`, from the same count the
normalisation uses. A chart without a scale is rule 4's second half — it renders a
shape whose magnitude the reader cannot recover.

## Screens

### Sites — "is anything wrong?"

1. `<h1>Sites</h1>` and one line: `3 configured · 1 needs attention`, or
   `3 configured · nothing needs attention`. The failing count is `--bad`, the calm
   phrase is `--mute`. The calm phrase claims only what the panel computed - that no
   site's key is failed and no site's last submission was refused. It must not say
   "all healthy": a window can hold a dozen refusals that no single last-submission
   test catches, and the readouts beside it would then be contradicting the headline.
2. Four readouts: **Sites**, **Needs attention**, **Sent 30d**, **Refused 30d**.
3. The fleet activity chart, thirty days, over the **configured** hosts only. A row
   recorded for a host that has since been removed from the config is not drawn and
   not counted: the fleet number has to be reconcilable against the site pages, and
   nothing on the page may count something the operator cannot navigate to.
4. The table: **Host · Key · Sent 7d · Refused 7d · Last success · Last result**.
   Host is a link in mono ink. Key is a dot and a word. `Sent` and `Refused` are
   right-aligned tabular numbers, and a non-zero refusal is `--bad`. A row that
   needs attention carries a `3px` inset on its left edge **in the verdict's own
   colour** — `--bad` for a refusal or no answer, `--warn` for throttling — drawn
   from the same value that tones the status word, so the edge and the word can
   never disagree. A scan therefore does not depend on reading every cell, and does
   not depend on colour alone either.
5. When the ledger cannot be read, the three ledger readouts and **Needs attention**
   print an em dash rather than a number. Attention is the union of a key failure and
   a refused last submission, and with the history gone the panel cannot evaluate
   half of it; a number it cannot fully justify is not printed. The rows keep their
   edges and their Key column, which is still true.
6. Rows are sorted by host and never reorder. A list that moves is a list you have
   to re-read; attention is carried by the summary, the edge and the count.
7. The windows are calendar days, not rolling hours: `Sent 30d`, the `Window 30d`
   filter and the chart's thirty bars all start at the midnight that begins the
   earliest counted day, from one calculation. A page must not count one period two
   ways. `24h` is the exception and says hours rather than days, because "the last
   24 hours" is a different and honest promise.

The token mask is **not** on this page. It is on the site page, behind a
disclosure. Withholding it is the difference between a table of six facts and a
table of five.

### Site — "what happened here?"

1. `<h1>` the host, then one line: key chip, coverage (`covers / · every path`),
   and when the key was last checked.
2. Four readouts: **Sent**, **Accepted** and **Refused** over the thirty-day window,
   and **Last success** over all time. The one readout that ignores the window is the
   one that has to: a site that stopped being accepted three months ago is the site the
   panel was opened to find, and a windowed "never" would hide exactly that.
3. The chart for this host.
4. Filters: `Window` (24h / 7d / 30d / All), `Show` (All / Failures), and a URL
   search. Each group carries its own `--fs-micro` label, because two unlabelled
   segments reading `all` was a bug worth a rule. Chips are links with
   `aria-current`.
5. The table: **When · URL · Result · From**. `When` is relative with the absolute
   in `title`. The URL is shown as its **path**, not its origin: every row on a
   per-site page shares one origin, so printing it fifty times is the one column that
   can be removed without losing anything, and the path is what distinguishes one row
   from another. One line, never wrapped, full URL in `title`. `Result` is the status
   word and the clause — `REFUSED 403` over `key file refused` — because an operator
   indexes on codes and a reader needs the words.
   Raw payload behind `<details>` where there is one: there never is. The ledger
   stores the engine's status and reason, not its body, so no row can carry a payload
   and the stylesheet carries no component for one.
6. `older →` pager, right-aligned, only when there is an older page.
7. `<details class="details">` labelled **Configuration**: key file URL, coverage,
   token mask. Facts that answer "what is configured" belong under a disclosure on
   the page that answers "what happened".

### Login

A `--r-lg` card, `380px`, centred. Brand above it, one password field, one full
width button, error inline in `--bad`. When no password is set, the card says so
and prints the command that sets one — a wrong-password message there would be a
lie and would hide the only instruction that fixes it.

### Errors

404 renders in the shell: status as `--fs-micro`, a title, one sentence of detail, and
a link back to the sites list. A 500 cannot, and that is not an oversight: the panel's
own renderer is what failed, so there is no shell left to draw inside. A bare status
line is the most a broken renderer can still produce.

## Status vocabulary

The panel does not print what the ledger stores. `humanise.go` owns the words, and the
two tables below are the whole of its vocabulary: what a refusal is called, and what
verdict word sits above it.

| Ledger | Printed |
| --- | --- |
| `key_rejected` | `key file refused` |
| `host_mismatch` | `host does not match the key` |
| `out_of_key_scope` | `outside the key's directory` |
| `rate_limited` / `429` | `the engine is throttling this address` |
| `engine_rejected` | `the engine refused it` |
| `engine_error` | `the engine did not answer` |
| `invalid_url` | `not an absolute url` |
| unknown reason | `unmapped reason: <code>` — named, not described: the code is what
the API and the log use, so it stays searchable |

The verdict word above the clause is `statusWord(status, reason)`:

| Status, reason | Word | Tone |
| --- | --- | --- |
| `200`/`202` and no reason | `accepted` | `--mute` |
| `429`/`503` | `throttled` | `--warn` |
| any non-empty reason | `refused` | `--bad` |
| empty reason, status `0` | `no answer` | `--bad` |
| anything else | `no answer` | `--bad` |

The third row is tested before the first, and that order is the decision: a row is
accepted exactly when its reason is empty, because that is the test the readouts count
with. A 200 carrying a reason can only come from a hand-edited or older-schema row, and
printing `accepted` above a `Refused` count and a red edge would be the panel
contradicting itself.

A refused row therefore reads `REFUSED 403` with `key file refused` beneath it. The
word answers the scan, the code answers the diagnosis, the clause answers the
question. `no answer` needs no clause: the word already says it, and printing both
would be the same fact twice.

`no answer` is the one word this build cannot currently produce: `engine_error`
returns before `Sent` is set, so `record` never writes a row with a status of 0, and
the word exists so that a row which somehow carries one — an older schema, a
hand-edited database — is never printed as the number `0`. A fabricated code is
worse than a missing one, and that is a property of the panel rather than of the
writer.

Key states, through `keyStateWord(state)`: `verified` (`--ok`), `failed` (`--bad`),
`unverified` (`--mute`). The ledger says `pending`; the panel never does — it is an
internal word, not a fact about the site. `checking` was the first word chosen for it
and it was wrong: a check that came back inconclusive is never going to resolve, so
the word has to be true both while a check is in flight and after it returns nothing.
`unverified` is, and the clause beside it carries the reason (`could not be fetched`).

## Data the pages read

The UI does not query the database. `ledger` grows two things and the view models
consume them:

```go
// hostSummary gains the split the readouts need.
type hostSummary struct {
    Sends      int       // inside the window
    SendsTotal int
    Accepted   int
    Refused    int
    LastAt     time.Time
    LastStatus int
    LastReason string
    LastOKAt   time.Time // zero when nothing was ever accepted
}

// dayCount is one bar of the activity chart.
type dayCount struct{ Day time.Time; Accepted, Refused int }

// daily returns exactly the days between since and now, oldest first, zero-filled
// - a chart with holes cannot be drawn without inventing the holes. An empty host
// means every host; the fleet chart does not use that, it calls this per configured
// site and sums the series, so a host removed from the config cannot be counted.
func (l *ledger) daily(host string, since, now time.Time) ([]dayCount, error)
```

One definition, used by both: a row is **accepted** when its reason is empty and
**refused** when it is not. That is the same test `summaryFailed` already makes, so
the readouts and the row tone can never disagree. `LastOKAt` is the newest accepted
row, and zero when nothing ever was.

## Rules

1. **Status before detail.** The answer to "is anything wrong" is on screen before
   anything is read.
2. **One page, one question.** A page that answers two is two pages.
3. **Colour means failure.** Ink is interactive, `--ok` is a verified key, and
   nothing else is chromatic.
4. **Every counted number carries its window; every time is relative.** `11` is wrong,
   `11 in 7d` is right. The one number with no window is last success, because it is a
   moment rather than a count, and a moment needs no denominator.
5. **A code and a word, or neither.** `403 · key file refused`. Never a bare code,
   never a fabricated `0`.
6. **Density over airiness.** `13–14px`, `40px` rows, no padding that earns
   nothing. Air is what made it look unfinished.
7. **Hairlines, not shadows.** One step of elevation, measured in borders.
8. **Server-rendered, no client state, no eval.** Every filter is a URL, every form
   works with the script off, and nothing compiles a string to JavaScript.
9. **Never show a secret.** Masks only, and the mask never widens.
10. **One clause per cell, and declared column widths.** A second sentence changes
    the row height, and the row height is the point.
11. **Empty states are unboxed.** A boxed empty list reads as the same component as
    a notice, and only one of those is the system talking.

## Narrow screens

Below `900px`: rail becomes a horizontal strip, readouts go `2 × 2`, the chart
keeps its full width (it scales), and the table becomes stacked blocks labelled
from `data-l`. That last one is CSS only — no second rendering path and no
`display: none` on the header that leaves a table unreadable.

## Checked by tests

This list is what a test actually guards today, not what it ought to. Three properties
named here when the document was written had no test behind them; the two worth
guarding are being added, and the third was never a property a test could check.

- `TestAdminPaletteHasContrast` recomputes the contrast of every informational token
  from `app.css` in both themes and fails below 4.5:1 against both surfaces, and below
  3:1 for `--control` against its surface. It enforces those floors rather than the
  exact ratios in the table above: the table records what was measured when the
  palette was chosen, and the floors are the promise that survives a later edit.
- `TestAdminPagesNeedNoScript` fails if any page carries a `<script>` tag or an `on*`
  attribute. The panel is opened when something is broken, so "the script did not
  load" must not be a way for it to fail.
- `TestAdminStatusWordAgreesWithTheReason` fails if a row the readouts count as refused
  can print `accepted`. That is the defect the 301 case exposed, and it is the one
  worth a test because the word, the clause and the count are computed in three places.

The rule "one clause per cell" stays a rule and not a test. The first version of that
test asserted one text node per `td`, which the Result cell fails by design — it holds a
word, a code and a clause. A test that has to be weakened to pass is not guarding the
rule, so the rule is enforced by review.

## Deliberately out

- Adding sites, rotating tokens, editing limits. The panel is read-only until the
  API's write surface is settled.
- Any client-side charting, any bundler, any build step in the release path.
- Live refresh or polling. A page is a document; reload it.
- A print stylesheet. Nobody pins an ops panel to a wall.
- **Starting the panel without a working ledger.** The password hash and the session
  key live in the ledger's database, so a ledger that will not open is a panel that
  will not build, and the process says so and exits. That is the one place the panel
  contradicts its own premise — it is opened when something is broken, and this is a
  kind of broken it cannot be opened for. Lifting it means finding the session key a
  home that is not the database, which is a security decision and not a styling one.
  The `history is unavailable` notice on the pages is for the other direction: a
  ledger that opened at startup and failed afterwards.
