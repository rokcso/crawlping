package main

// The admin panel: a second listener, a password, and four pages.
//
// It is deliberately its own listener rather than a path on the API's. The port a
// Worker calls must never serve HTML, and keeping the two apart by address is
// stronger than keeping them apart by a condition inside one handler. It is also
// the surface that will later add sites and rotate tokens, so the split is made
// before it has anything to protect.
//
// Three decisions are worth knowing before reading the code.
//
//   - No client-side state, no script, and no JSON API. The server renders HTML
//     with html/template, every filter is a URL and every form is an ordinary
//     form post. The panel holds every site token server-side, so the less code
//     that touches the DOM the less there is to get wrong - and it is opened when
//     something else is broken, which is the worst moment to depend on a script
//     that may not have loaded. htmx was 48 KiB of JavaScript for one sign-out
//     button; with it gone nothing on any page needs script-src at all.
//   - The session is a signed cookie, not a row in a table. There is one operator
//     and no user list. The cookie carries its own expiry and its CSRF token,
//     signed with a key kept in the ledger's database. Changing the password
//     rotates that key, which invalidates every outstanding session - that is the
//     revocation story, and it is the right size for one person.
//   - Every page is built from the same three inputs: the config, the key states
//     and the ledger's summaries. The chart and the readouts above it are summed
//     from one daily() series per page, so a bar and a number cannot disagree
//     about the same rows.

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

const (
	// adminCookieName is the session cookie. The __Host- prefix makes the browser
	// refuse it unless it is Secure, has Path=/ and carries no Domain - which is
	// exactly the shape wanted. It is only usable over https, so it is applied
	// when the request arrived over TLS and skipped on plain http, where a
	// __Host- cookie would simply be dropped and the panel unusable on loopback.
	adminCookieName      = "__Host-crawlping_admin"
	adminCookieNamePlain = "crawlping_admin"

	// adminSessionLifetime is how long a login lasts. Short enough that a
	// forgotten browser is not an open door, long enough not to be an annoyance.
	adminSessionLifetime = 12 * time.Hour

	// adminPageSize is how many ledger rows one page of history shows.
	adminPageSize = 50
)

// CSP for every admin response. default-src 'none' instead of 'self' is the
// narrowing this build earned by deleting the script: no page loads one, so
// nothing needs script-src, and a policy that names only what it uses is one an
// operator can read and check. style-src stays because the stylesheet is a file.
//
// This is also why no template carries a style attribute: with no
// 'unsafe-inline' the browser drops one silently, which is exactly how the
// previous panel's column widths broke. Geometry lives in attributes the policy
// does not police (SVG's x/y/width/height), and every width in the stylesheet is
// a class.
//
// frame-ancestors 'none' and base-uri 'none' close the two ways a page like this
// is usually abused: framed into someone else's site, or having its relative URLs
// rewritten by an injected <base>.
const adminCSP = "default-src 'none'; style-src 'self'; img-src 'self' data:; " +
	"font-src 'self'; form-action 'self'; frame-ancestors 'none'; " +
	"base-uri 'none'; object-src 'none'"

// ui is the admin panel. It reads the same server state the API does, and owns
// nothing except its templates and its session key.
type ui struct {
	srv   *server
	log   *slog.Logger
	pages map[string]*template.Template
	// key signs session cookies and is read once, when the panel is built.
	//
	// Reading it per request would put a database round trip in front of every
	// page, and would make the panel unusable during any database hiccup - the one
	// moment an operator most wants to look at it. The cost is that rotating the
	// key takes effect on restart, which is what `admin set-password` already tells
	// the operator to do.
	key []byte
}

// adminSession is what the cookie carries. It is signed, not encrypted, and
// nothing secret goes in it: the expiry and the CSRF token are both things the
// holder is allowed to know.
type adminSession struct {
	Expires int64  `json:"exp"`
	CSRF    string `json:"csrf"`
}

func newUI(srv *server, log *slog.Logger) (*ui, error) {
	pages := make(map[string]*template.Template, 5)

	// Parsed at startup, so a template that does not compile is a process that
	// refuses to start rather than a 500 the first time somebody opens the page.
	names, err := fs.Glob(templateFS, "templates/*.html")
	if err != nil {
		return nil, err
	}

	// shells and fragments are parsed with each page but are not pages
	// themselves: they have no "content" block of their own.
	notAPage := map[string]bool{"layout": true, "fragments": true}

	for _, name := range names {
		base := strings.TrimSuffix(strings.TrimPrefix(name, "templates/"), ".html")
		if notAPage[base] {
			continue
		}

		page, err := template.New(base).Funcs(templateFuncs()).
			ParseFS(templateFS, "templates/layout.html", "templates/fragments.html", name)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		pages[base] = page
	}

	key, err := loadSessionKey(srv, log)
	if err != nil {
		return nil, fmt.Errorf("load the session key: %w", err)
	}

	return &ui{srv: srv, log: log, pages: pages, key: key}, nil
}

func (u *ui) routes() http.Handler {
	mux := http.NewServeMux()

	static, err := fs.Sub(staticFS, "static")
	if err != nil {
		// Unreachable: the directory is embedded above. A nil handler here would
		// take the panel down in a way that looks like a broken asset.
		panic(err)
	}
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(static))))

	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		// The mux's "/" matches everything, so an unknown path must not fall
		// through to the sites page: a typo would look like a working link.
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "/admin/sites", http.StatusSeeOther)
	})

	// A typo under the panel's own prefix belongs in the panel's shell, the way an
	// unknown host does: a bare "404 page not found" in a console reads as the
	// console being broken rather than as the address being wrong. requireAdmin
	// first, because the shell carries the rail and the rail names every host this
	// instance serves - a signed-out visitor gets the login form instead.
	mux.HandleFunc("GET /admin/", u.requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		u.renderError(w, r, http.StatusNotFound, "Page not found",
			"That address is not part of this panel.")
	}))

	mux.HandleFunc("GET /admin/login", u.handleLoginPage)
	mux.HandleFunc("POST /admin/login", u.handleLogin)
	mux.HandleFunc("POST /admin/logout", u.handleLogout)
	mux.HandleFunc("GET /admin/sites", u.requireAdmin(u.handleSites))
	mux.HandleFunc("GET /admin/sites/{host}", u.requireAdmin(u.handleSiteHistory))

	return mux
}

// ---------------------------------------------------------------- sessions

// sessionKey returns the key that signs session cookies, generating and storing
// one the first time.
//
// It lives in the database so that a restart does not log the operator out, and
// so that changing the password can rotate it. A key regenerated per process
// would do neither.
func loadSessionKey(srv *server, log *slog.Logger) ([]byte, error) {
	existing, err := srv.ledger.setting(settingSessionKey)
	if err != nil {
		return nil, err
	}

	if existing != "" {
		key, err := hex.DecodeString(existing)
		if err != nil || len(key) != 32 {
			// A truncated or corrupt key is not recoverable and not worth
			// guessing at: mint a new one, which logs everyone out and is the
			// correct outcome for "the key file is wrong".
			log.Warn("session key in the database is unusable, replacing it; everyone is logged out", "error", err)
			existing = ""
		} else {
			return key, nil
		}
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generate a session key: %w", err)
	}
	if err := srv.ledger.setSetting(settingSessionKey, hex.EncodeToString(key)); err != nil {
		return nil, err
	}

	return key, nil
}

// issueSession signs a fresh session and sets the cookie.
func (u *ui) issueSession(w http.ResponseWriter, r *http.Request) error {
	csrf := make([]byte, 16)
	if _, err := rand.Read(csrf); err != nil {
		return fmt.Errorf("generate a csrf token: %w", err)
	}

	session := adminSession{
		Expires: time.Now().Add(adminSessionLifetime).Unix(),
		CSRF:    hex.EncodeToString(csrf),
	}

	payload, err := json.Marshal(session)
	if err != nil {
		return err
	}

	encoded := base64.RawURLEncoding.EncodeToString(payload)
	value := encoded + "." + base64.RawURLEncoding.EncodeToString(sign(u.key, []byte(encoded)))

	http.SetCookie(w, &http.Cookie{
		Name:     u.cookieName(r),
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   u.secureCookie(r),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(adminSessionLifetime.Seconds()),
	})

	return nil
}

// readSession returns the session a request carries, and whether it is valid.
// A tampered value, a wrong signature and an expired session are all "not
// signed in": none of them is worth telling the caller apart, because the answer
// is the same and the difference is information.
func (u *ui) readSession(r *http.Request) (adminSession, bool) {
	cookie, err := r.Cookie(u.cookieName(r))
	if err != nil || cookie.Value == "" {
		return adminSession{}, false
	}

	encoded, signature, found := strings.Cut(cookie.Value, ".")
	if !found {
		return adminSession{}, false
	}

	got, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil || !hmac.Equal(got, sign(u.key, []byte(encoded))) {
		return adminSession{}, false
	}

	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return adminSession{}, false
	}

	var session adminSession
	if err := json.Unmarshal(payload, &session); err != nil {
		return adminSession{}, false
	}

	if session.Expires == 0 || time.Now().After(time.Unix(session.Expires, 0)) {
		return adminSession{}, false
	}

	return session, true
}

// clearSession overwrites the cookie with an expired one.
func (u *ui) clearSession(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     u.cookieName(r),
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   u.secureCookie(r),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
}

func sign(key, message []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(message)

	return mac.Sum(nil)
}

// secureCookie reports whether the browser reached this process over TLS. It is
// read from the connection first and from X-Forwarded-Proto second, because the
// documented deployment puts a Tunnel in front and the process itself only ever
// sees plain http.
//
// Trusting the header is safe in the direction that matters: if it lies and says
// https when the connection was plain, the cookie is simply not sent and the
// login fails - never the other way round.
func (u *ui) secureCookie(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}

	return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// cookieName uses the __Host- prefix only when it will be honoured, because a
// browser silently drops a __Host- cookie that is not Secure and the panel would
// then be impossible to use on loopback.
func (u *ui) cookieName(r *http.Request) string {
	if u.secureCookie(r) {
		return adminCookieName
	}

	return adminCookieNamePlain
}

// ---------------------------------------------------------------- middleware

// requireAdmin refuses anything without a valid session.
//
// A request without one is redirected to the form, and a plain 303 is the whole
// story now that no page asks for a fragment: there is no script left that would
// want a different answer, and a browser following the redirect lands on the
// form with the address bar telling the truth about where it is.
func (u *ui) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := u.readSession(r); !ok {
			http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
			return
		}

		u.securityHeaders(w)
		next(w, r)
	}
}

// checkCSRF is the second half of the same guard: a valid session proves who is
// asking, and this proves the request came from a form this panel rendered.
//
// Both halves are needed. SameSite=Strict already stops a cross-site form post
// from carrying the cookie at all, but it is a browser default that can be
// weakened by a future change and does nothing for a client that ignores it, so
// the token and the origin are checked as well rather than instead.
func (u *ui) checkCSRF(w http.ResponseWriter, r *http.Request, session adminSession) bool {
	if !sameOrigin(r) {
		u.log.Warn("admin request refused", "reason", "cross_origin", "path", r.URL.Path, "remote", r.RemoteAddr)
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return false
	}

	given := r.PostFormValue("csrf")
	if subtle.ConstantTimeCompare([]byte(given), []byte(session.CSRF)) != 1 {
		u.log.Warn("admin request refused", "reason", "bad_csrf", "path", r.URL.Path, "remote", r.RemoteAddr)
		http.Error(w, "stale or missing form token; reload the page", http.StatusForbidden)
		return false
	}

	return true
}

// sameOrigin reports whether an unsafe request came from a page this process
// served.
//
// Sec-Fetch-Site is the honest signal when a browser sends it. Origin is the
// fallback, and its absence on a POST is refused rather than allowed: every
// browser sends Origin on an unsafe method, so a request without one did not come
// from this panel's form.
func sameOrigin(r *http.Request) bool {
	switch site := r.Header.Get("Sec-Fetch-Site"); site {
	case "same-origin", "none":
		return true
	case "":
		// No metadata; fall through to Origin.
	default:
		return false
	}

	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}

	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}

	return strings.EqualFold(parsed.Host, r.Host)
}

func (u *ui) securityHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy", adminCSP)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
}

// ---------------------------------------------------------------- rendering

func (u *ui) render(w http.ResponseWriter, page string, status int, data any) {
	tmpl, known := u.pages[page]
	if !known {
		u.log.Error("no such page", "page", page)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// The buffer is filled before anything is written, so a template that fails
	// halfway leaves a 500 rather than half a page followed by garbage.
	var body strings.Builder
	if err := tmpl.ExecuteTemplate(&body, "layout", data); err != nil {
		u.log.Error("render failed", "page", page, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	u.securityHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body.String()))
}

// ---------------------------------------------------------------- pages

type loginPage struct {
	Common
	Error     string
	ResetHint string
	HasReset  bool
}

func (u *ui) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := u.readSession(r); ok {
		http.Redirect(w, r, "/admin/sites", http.StatusSeeOther)
		return
	}

	page := loginPage{Common: u.common(r, "Sign in")}
	if hash, err := u.srv.ledger.setting(settingAdminPassword); err != nil || hash == "" {
		page.HasReset = true
		page.ResetHint = passwordResetHint("config.yaml")
	}

	u.render(w, "login", http.StatusOK, page)
}

func (u *ui) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		u.log.Warn("admin login refused", "reason", "cross_origin", "remote", r.RemoteAddr)
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}

	hash, err := u.srv.ledger.setting(settingAdminPassword)
	if err != nil {
		u.log.Error("could not read the admin password", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if hash == "" {
		// No password set. Answering "wrong password" here would be a lie and
		// would hide the one instruction that fixes it.
		u.render(w, "login", http.StatusForbidden, loginPage{
			Common:    u.common(r, "Sign in"),
			Error:     "no password is set yet",
			HasReset:  true,
			ResetHint: passwordResetHint("config.yaml"),
		})
		return
	}

	ok, needsRehash, err := verifyPassword(hash, r.PostFormValue("password"))
	if err != nil {
		u.log.Error("stored admin password hash is unusable", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if !ok {
		u.log.Warn("admin login failed", "remote", r.RemoteAddr)
		// Deliberately the same page and status for every failure, and no detail
		// about why: the only useful signal to a guesser is whether it worked.
		u.render(w, "login", http.StatusUnauthorized, loginPage{
			Common: u.common(r, "Sign in"),
			Error:  "wrong password",
		})
		return
	}

	if needsRehash {
		// The stored hash was made with weaker parameters than this build uses.
		// A successful login is the only moment the plaintext is in hand, so it
		// is the only moment this can be fixed without asking for anything.
		if upgraded, err := hashPassword(r.PostFormValue("password")); err == nil {
			if err := u.srv.ledger.setSetting(settingAdminPassword, upgraded); err != nil {
				u.log.Warn("could not upgrade the stored password hash", "error", err)
			}
		}
	}

	if err := u.issueSession(w, r); err != nil {
		u.log.Error("could not issue a session", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	u.log.Info("admin login", "remote", r.RemoteAddr)
	http.Redirect(w, r, "/admin/sites", http.StatusSeeOther)
}

func (u *ui) handleLogout(w http.ResponseWriter, r *http.Request) {
	session, ok := u.readSession(r)
	if !ok {
		http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
		return
	}
	if !u.checkCSRF(w, r, session) {
		return
	}

	u.clearSession(w, r)
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
}

// ---------------------------------------------------------------- view models

// chartDays is the span the activity chart and the readouts above it cover.
// Thirty shows a bad week against a good month: a shorter window hides a slow
// decline, and a longer one flattens a spike into nothing.
const chartDays = 30

// summaryDays is the window the rail and the sites table count over. Seven days
// answers "is this being used lately" without the number swinging on a single
// evening, and it is the same seven days the site page's 7d chip selects.
const summaryDays = 7

// noValue is what a readout or a cell prints when the ledger that would answer it
// is not there. It is deliberately not 0: "nothing was sent" and "nothing can be
// known" are different statements, and only one of them is true without a ledger.
const noValue = "—"

// windowStart is the midnight that begins the earliest UTC day a whole-day window
// counts, with today as the last one.
//
// Every day-counted window in the panel goes through this: the chart's thirty bars,
// the site page's 7d and 30d chips, and the seven-day counts in the rail and the
// sites table. They used to disagree - the readout counted calendar days from
// midnight while the table counted a rolling 30 x 24h - so a page could show
// "Sent 30d 3" above a table of four rows. One function, one period.
func windowStart(days int, now time.Time) time.Time {
	return startOfUTCDay(now).AddDate(0, 0, -(days - 1))
}

// chartSince is the first bar's day. The series is made of whole UTC days, so it
// starts at a day boundary: asked for from an instant, the first bar would cover
// the leftover hours of an earlier day and be shorter than the one beside it for
// no reason a reader could see.
func chartSince(now time.Time) time.Time {
	return windowStart(chartDays, now)
}

// summaryWindow is how far back a seven-day count reaches, as a duration because
// summaries() takes one. It is derived from windowStart rather than written as
// 7*24h so that "seven days" means the same seven days everywhere: the cutoff lands
// on the midnight that starts the earliest counted day.
func summaryWindow(now time.Time) time.Duration {
	return now.Sub(windowStart(summaryDays, now))
}

// firstErr answers the first error, so a page that made two reads can report the
// one that failed instead of a summary of both.
func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}

	return nil
}

// ledgerNote is the one sentence a page says when its history half is missing.
// The error is included: "not available" without a reason is a page that knows
// something the operator does not.
func ledgerNote(err error) string {
	return "the submission ledger is not available: " + err.Error()
}

// ---------------------------------------------------------------- rail

// railEntry is one configured site in the left rail: the switch to its page, and
// the three facts a switch carries - what is known about its key, how much it has
// been used, and whether this is the page already open.
type railEntry struct {
	Host string
	// KeyWord is the state in words and DotTone its colour, because the dot alone
	// would be colour-only: the word goes to the dot's aria-label so a screen
	// reader hears what a sighted reader sees.
	KeyWord string
	DotTone string
	Sends   int
	// Counted is false when the ledger could not be read, so the rail prints no
	// number rather than a zero it cannot back up.
	Counted bool
	Current bool
}

// rail is the site list. It is not decoration: with three sites it is the fastest
// way to switch, with thirty it is the only way, and it gives every page the left
// edge the previous layout was missing.
type rail struct {
	Entries []railEntry
	Current string
}

// buildRail is built from the summaries the page already asked for, so the rail
// and the table cannot show two different seven-day counts for one host.
func buildRail(rt *runtime, states map[string]keyRecord, summaries map[string]hostSummary, counted bool, current string) *rail {
	out := &rail{Current: current}

	for _, site := range rt.sites {
		entry := railEntry{
			Host:    site.Host,
			KeyWord: keyStateWord(keyStatePending),
			DotTone: keyTone(keyStatePending),
			Counted: counted,
		}

		if record, known := states[site.Host]; known {
			entry.KeyWord = keyStateWord(record.State)
			entry.DotTone = keyTone(record.State)
		}
		if summary, known := summaries[site.Host]; known {
			entry.Sends = summary.Sends
		}

		entry.Current = site.Host == current
		out.Entries = append(out.Entries, entry)
	}

	// Sorted by host and left that way. A list that reorders itself is a list you
	// have to re-read, and attention is carried by the dot and the page summary.
	sort.Slice(out.Entries, func(i, j int) bool { return out.Entries[i].Host < out.Entries[j].Host })

	return out
}

// keyTone is the colour class for a key state. Verified is --ok, failed is --bad,
// and anything else is idle: a check that has not finished is not news, so it gets
// the quietest thing on the page rather than the loudest.
func keyTone(state keyState) string {
	switch state {
	case keyStateVerified:
		return "ok"
	case keyStateFailed:
		return "bad"
	}

	return "idle"
}

// statusTone is the colour class for an engine verdict, derived from the word the
// verdict prints rather than from a second switch over the same status.
//
// That is the rule, not a shortcut. A row shows a word and an edge, and the two are
// the same claim about the same fact: the panel had a defect where a throttled row
// carried an amber word inside a red edge, which reads as two different verdicts on
// one row. Deriving the colour from statusWord makes that unrepresentable - there is
// no way to add a tone to the table without adding a word to it.
//
// Accepted is untinted on purpose: an accepted submission is --mute, because colour
// in this panel means failure and a healthy page has no chromatic pixels at all.
// Throttling is --warn, which is the one outcome that asks for patience rather than
// a fix. "no answer" is --bad, including a status of 0: nothing came back, and that
// is a failure, not an idle state.
func statusTone(status int, reason string) string {
	switch statusWord(status, reason) {
	case "accepted":
		return ""
	case "throttled":
		return "warn"
	}

	return "bad"
}

// attentionTone is the colour of a row's left edge on the overview: the verdict that
// put the row in the attention list.
//
// A failed key is the worse fact of the two that can raise a row, so it wins - red,
// which is what keyTone already says about it. Otherwise the edge is the last
// submission's own tone. Either way the edge is a tone the row already prints in
// words, never a third opinion.
func attentionTone(key keyState, last hostSummary) string {
	if key == keyStateFailed {
		return keyTone(key)
	}

	return statusTone(last.LastStatus, last.LastReason)
}

// resultLabel is the word and the code a row is scanned by: "refused 403".
//
// The code stays because an operator indexes on it and it is what the engine's
// documentation and the log use; the word stays because a code alone is not an
// answer. A status of zero prints the word alone - there is no code, and printing
// the 0 would be inventing one.
func resultLabel(status int, reason string) string {
	word := statusWord(status, reason)
	if status == 0 {
		return word
	}

	return word + " " + strconv.Itoa(status)
}

// lastOKLabel is "when did this last work", in the words an operator says it in,
// with the absolute time kept for the title. It reaches past the window on
// purpose: a site that stopped being accepted three months ago is exactly the site
// this page is opened to find.
func lastOKLabel(at, now time.Time) (word, stamp string, ok bool) {
	if at.IsZero() {
		return "never", "", false
	}

	return ageForHumans(at, now), at.Format(time.RFC3339), true
}

// ---------------------------------------------------------------- readouts

// readout is one cell of the strip above the chart: a label, the window it covers,
// and the value as a string because half of them are words ("3d ago", "—") and the
// number formatting belongs with the thing that knows the window.
type readout struct {
	Label  string
	Window string
	Value  string
	// Tone is "" or "bad": a readout is coloured only when its number is a
	// failure, so "Needs attention 1" is the loudest thing on a bad page and
	// "Sites 3" never competes with it.
	Tone string
	// Title is the exact fact behind a value that summarises one - the absolute
	// timestamp behind "3w ago". Empty when the value is already the whole fact,
	// because a tooltip that repeats the number under it is noise.
	Title string
}

// fleetSeries adds the configured hosts' daily series together.
//
// daily() answers one host or every host, and "every host" includes hosts this
// instance no longer serves: their rows are still in the ledger, so a fleet total
// built that way counts submissions the operator cannot navigate to and the readout
// stops equalling the sum of the site pages. Summing the configured hosts costs one
// statement each and is the only way to say "every site on this page" with the query
// the ledger offers.
func fleetSeries(l *ledger, sites []Site, since, now time.Time) ([]dayCount, error) {
	var fleet []dayCount

	for _, site := range sites {
		series, err := l.daily(site.Host, since, now)
		if err != nil {
			return nil, err
		}

		if fleet == nil {
			fleet = make([]dayCount, len(series))
			for i, day := range series {
				fleet[i].Day = day.Day
			}
		}
		for i, day := range series {
			if i >= len(fleet) {
				break
			}
			fleet[i].Accepted += day.Accepted
			fleet[i].Refused += day.Refused
		}
	}

	return fleet, nil
}

// sumSeries adds a chart series up. The Sent and Refused readouts are the bars the
// reader can see added together, not a second query that would agree with almost
// all of them.
func sumSeries(series []dayCount) (accepted, refused int) {
	for _, day := range series {
		accepted += day.Accepted
		refused += day.Refused
	}

	return accepted, refused
}

// ---------------------------------------------------------------- chart

// The chart's geometry, in viewBox units. The SVG is 720×80 and CSS scales it, so
// nothing here is measured at render time and nothing depends on the viewport.
const (
	chartViewWidth  = 720
	chartViewHeight = 80
	// The top leaves air above the tallest bar so it is not clipped, and the floor
	// leaves two pixels below the baseline so a full-height bar still reads as a
	// bar standing on a floor rather than as a filled block.
	chartTop   = 2
	chartFloor = 76
	// chartStub is what a day with nothing gets: a 2px hairline at the baseline.
	// Zero is a fact, and an absent bar reads as missing data instead.
	chartStub = 2
)

// chartBar is one day, already placed. The template prints these as <rect>
// attributes: SVG geometry is not a style attribute, which is why it survives a
// CSP with no 'unsafe-inline' - the same policy that silently dropped the previous
// layout's column widths.
type chartBar struct {
	X, Width             int
	AcceptedY, AcceptedH int
	RefusedY, RefusedH   int
	Stub                 bool
	// Title is the sentence the bar explains itself with on hover, without a line
	// of JavaScript: "14 Nov · 6 accepted · 2 refused".
	Title string
}

// chart is a placed series and the one sentence that describes it.
//
// A nil chart renders nothing at all. That is the honest answer when there is no
// ledger: thirty empty bars assert "nothing was sent for a month", and this
// instance has no basis for that claim when it has no history to read.
type chart struct {
	Bars  []chartBar
	Label string
	// Peak is the busiest day's total, which is the number every bar is scaled
	// against. The legend prints it: a chart normalised to an unnamed maximum says
	// "that bar is the tallest" and never "that bar is 24", so a reader could not
	// tell a busy month from a quiet one without hovering every day in turn.
	Peak int
}

// buildChart places a series. A day's bar is proportional to its count against the
// busiest day, with the refused portion stacked above the accepted one: the
// refused part is what the scan is looking for, and stacking keeps one day to one
// column so the time axis stays readable.
func buildChart(series []dayCount) *chart {
	if len(series) == 0 {
		return nil
	}

	peak, accepted, refused := 0, 0, 0
	for _, day := range series {
		accepted += day.Accepted
		refused += day.Refused
		if total := day.Accepted + day.Refused; total > peak {
			peak = total
		}
	}

	slot := chartViewWidth / len(series)
	width := slot - slot/3
	drawable := chartFloor - chartTop

	// height turns a count into pixels against the busiest day. The rounding is
	// what keeps a small day visible at all, and the floor of one pixel is what
	// stops a single refusal from disappearing into a rounded zero.
	height := func(count int) int {
		if count == 0 {
			return 0
		}

		h := int(math.Round(float64(count) * float64(drawable) / float64(peak)))
		if h < 1 {
			h = 1
		}

		return h
	}

	out := &chart{Bars: make([]chartBar, 0, len(series)), Peak: peak}
	for i, day := range series {
		bar := chartBar{
			X:     i*slot + (slot-width)/2,
			Width: width,
			Title: fmt.Sprintf("%s · %d accepted · %d refused", day.Day.Format("2 Jan"), day.Accepted, day.Refused),
		}

		if day.Accepted+day.Refused == 0 {
			bar.Stub = true
			bar.AcceptedY = chartFloor - chartStub
			bar.AcceptedH = chartStub
			out.Bars = append(out.Bars, bar)
			continue
		}

		bar.AcceptedH = height(day.Accepted)
		bar.RefusedH = height(day.Refused)
		// Rounding two segments separately can ask for one pixel more than the
		// chart has; clipping the refused segment keeps the stack inside the frame
		// without moving the accepted one off the baseline.
		if bar.RefusedH > drawable-bar.AcceptedH {
			bar.RefusedH = drawable - bar.AcceptedH
		}
		bar.AcceptedY = chartFloor - bar.AcceptedH
		bar.RefusedY = bar.AcceptedY - bar.RefusedH
		out.Bars = append(out.Bars, bar)
	}

	out.Label = fmt.Sprintf("%s to %s, one bar per day: %d accepted, %d refused",
		series[0].Day.Format("2 Jan 2006"),
		series[len(series)-1].Day.Format("2 Jan 2006"),
		accepted, refused)

	return out
}

// ---------------------------------------------------------------- sites

// siteRow is one line of the sites table: the config, what is known about its key,
// and what the ledger remembers. Every ledger fact is a string because it is either
// a formatted number or noValue, and every one of them can be unreadable: the page
// renders the configuration half whether or not there is a database behind it.
type siteRow struct {
	Host      string
	KeyState  keyState
	KeyWord   string
	KeyTone   string
	Attention bool
	Sent      string
	Refused   string
	// RefusedBad colours a non-zero refusal, which is the one number on the page
	// that is worth a colour of its own.
	RefusedBad bool
	LastOK     string
	LastOKAt   string
	HasLastOK  bool
	// LastResult is the word and the code - "refused 403" - and nothing else. The
	// clause it would need to explain itself is one click away, on the site page:
	// a second sentence here would change the row height, and the row height is
	// what makes six facts scannable.
	LastResult string
	ResultTone string
	// AttentionTone colours the row's left edge. It is separate from ResultTone
	// because a row can be raised by a failed key while its last submission was
	// accepted, and the edge must then say what the key says, not stay unpainted.
	AttentionTone string
}

// sitesPage answers "is anything wrong, and where?".
type sitesPage struct {
	Common
	Rows      []siteRow
	Total     int
	Attention int
	Readouts  []readout
	Chart     *chart
	// HistoryReady says whether the ledger answered. When it did not, the page
	// says why and the readouts and cells it would have filled print noValue.
	HistoryReady bool
	HistoryNote  string
}

func (u *ui) handleSites(w http.ResponseWriter, r *http.Request) {
	rt := u.srv.rt.Load()
	now := time.Now()
	states := u.srv.keyStatesSnapshot(rt)

	page := sitesPage{Common: u.common(r, "Sites"), Total: len(rt.sites)}

	// Both reads are the same availability question. If either fails the page has
	// no history half: it drops the chart rather than drawing thirty empty bars,
	// and prints noValue rather than a zero it cannot stand behind.
	summaries, summaryErr := u.srv.ledger.summaries(summaryWindow(now))
	series, seriesErr := fleetSeries(u.srv.ledger, rt.sites, chartSince(now), now)
	if err := firstErr(summaryErr, seriesErr); err != nil {
		summaries, series = nil, nil
		page.HistoryNote = ledgerNote(err)
	} else {
		page.HistoryReady = true
		page.Chart = buildChart(series)
	}

	for _, site := range rt.sites {
		row := siteRow{
			Host:       site.Host,
			KeyState:   keyStatePending,
			KeyWord:    keyStateWord(keyStatePending),
			KeyTone:    keyTone(keyStatePending),
			Sent:       noValue,
			Refused:    noValue,
			LastOK:     noValue,
			LastResult: noValue,
		}

		if record, known := states[site.Host]; known {
			row.KeyState = record.State
			row.KeyWord = keyStateWord(record.State)
			row.KeyTone = keyTone(record.State)
		}

		summary, recorded := summaries[site.Host]
		if page.HistoryReady {
			if recorded {
				row.Sent = strconv.Itoa(summary.Sends)
				row.Refused = strconv.Itoa(summary.Refused)
				row.RefusedBad = summary.Refused > 0
				row.LastResult = resultLabel(summary.LastStatus, summary.LastReason)
				row.ResultTone = statusTone(summary.LastStatus, summary.LastReason)
			} else {
				// A host with no rows at all is a fact the ledger can state: it has
				// never been sent. That is different from a host whose rows could
				// not be read, which is the noValue case above.
				row.Sent, row.Refused = "0", "0"
				row.LastResult = "nothing sent"
			}

			row.LastOK, row.LastOKAt, row.HasLastOK = lastOKLabel(summary.LastOKAt, now)
		}

		// One row needs attention when its key is known bad, or when its last
		// submission was refused by the engine. A pending key is not attention: it
		// is a check that has not finished, which is the least actionable thing a
		// page like this can say.
		row.Attention = row.KeyState == keyStateFailed || summaryFailed(summary)
		if row.Attention {
			row.AttentionTone = attentionTone(row.KeyState, summary)
			page.Attention++
		}

		page.Rows = append(page.Rows, row)
	}

	sort.Slice(page.Rows, func(i, j int) bool { return page.Rows[i].Host < page.Rows[j].Host })

	accepted, refused := sumSeries(series)

	// "Needs attention" is the one readout built from two facts, and one of them is
	// the ledger's last result. Without the ledger the count is not wrong so much as
	// incomplete, and an incomplete number printed as if it were whole is worse than
	// no number: the rows' own edges and the Key column still carry what is known.
	attention := readout{Label: "Needs attention", Value: noValue}
	if page.HistoryReady {
		attention.Value = strconv.Itoa(page.Attention)
		if page.Attention > 0 {
			attention.Tone = "bad"
		}
	}

	sent := readout{Label: "Sent", Window: "30d", Value: noValue}
	refusedReadout := readout{Label: "Refused", Window: "30d", Value: noValue}
	if page.HistoryReady {
		sent.Value = strconv.Itoa(accepted + refused)
		refusedReadout.Value = strconv.Itoa(refused)
		if refused > 0 {
			refusedReadout.Tone = "bad"
		}
	}

	page.Readouts = []readout{
		{Label: "Sites", Value: strconv.Itoa(len(rt.sites))},
		attention,
		sent,
		refusedReadout,
	}

	page.Common.Rail = buildRail(rt, states, summaries, page.HistoryReady, "")

	u.render(w, "sites", http.StatusOK, page)
}

// summaryFailed reports whether the last submission to this host was refused.
// An accepted batch has an empty reason, so this is the same test the ledger uses.
func summaryFailed(summary hostSummary) bool {
	return summary.LastReason != ""
}

// ---------------------------------------------------------------- site page

// historyPage answers "what exactly happened here, and when?".
type historyPage struct {
	Common
	Host      string
	Entries   []ledgerRow
	Count     int
	Ready     bool
	Note      string
	KeyState  keyState
	KeyWord   string
	KeyTone   string
	KeyDetail string
	KeyFile   string
	Covers    string
	TokenMask string
	Checked   string
	Readouts  []readout
	Chart     *chart
	// Filters, so the chips can show which choice is on.
	Range    string
	Result   string
	Search   string
	OlderURL string
}

// ledgerRow is one row as the page shows it. Timestamps are formatted here rather
// than in the template so there is one format and it is UTC; the relative form is
// what a reader scans and the absolute one is in the title.
type ledgerRow struct {
	// Path is what the cell shows: the part of the URL that differs between rows,
	// on a page where every row shares one origin. URL is kept for the cell's title,
	// which is the only place the full address is still worth printing.
	Path   string
	URL    string
	Age    string
	SentAt string
	// Result is the word and the code: "refused 403". Never a bare code, and never
	// the fabricated 0 a status of zero would print.
	Result string
	Tone   string
	Clause string
	Remote string
	OK     bool
}

// rangeParam turns the range segment into a lower bound for the query.
//
// Whole-day windows start at the midnight that begins their first day, which is the
// same boundary the chart and the readouts use: the table and the numbers above it
// must count the same rows. 24h is the exception and stays rolling, because "the
// last 24 hours" is a different promise from "the last seven days" and its label
// says hours rather than a day count.
func rangeParam(value string, now time.Time) (time.Time, string) {
	switch value {
	case "24h":
		return now.Add(-24 * time.Hour), "24h"
	case "30d":
		return windowStart(chartDays, now), "30d"
	case "all":
		return time.Time{}, "all"
	default:
		return windowStart(summaryDays, now), "7d"
	}
}

func (u *ui) handleSiteHistory(w http.ResponseWriter, r *http.Request) {
	rt := u.srv.rt.Load()
	host := canonicalHost(r.PathValue("host"))
	now := time.Now()

	// The host has to be one this instance actually serves. Without this, the page
	// would happily read the ledger for a host that was removed from the config.
	site := rt.siteByHost(host)
	if site == nil {
		u.renderError(w, r, http.StatusNotFound, "Host not configured",
			"This instance does not submit for that host any more.")
		return
	}

	states := u.srv.keyStatesSnapshot(rt)
	query := r.URL.Query()

	page := historyPage{
		Common:    u.common(r, site.Host),
		Host:      site.Host,
		KeyState:  keyStatePending,
		KeyWord:   keyStateWord(keyStatePending),
		KeyTone:   keyTone(keyStatePending),
		KeyFile:   site.KeyLocation,
		Covers:    coversLabel(site.PathScope),
		TokenMask: maskedToken(site.Token),
		Search:    strings.TrimSpace(query.Get("q")),
	}

	if record, known := states[site.Host]; known {
		page.KeyState = record.State
		page.KeyWord = keyStateWord(record.State)
		page.KeyTone = keyTone(record.State)
		// The engine's own explanation, reduced to a clause. A failed key with no
		// explanation is the one case where the header cannot say why, and that is
		// worth flagging rather than leaving blank.
		page.KeyDetail = keyClause(record.Detail)
		if !record.CheckedAt.IsZero() {
			page.Checked = "checked " + ageForHumans(record.CheckedAt, now)
		}
	}
	if page.Checked == "" {
		// Never checked is not the same as checked a long time ago: ageForHumans
		// would say "never" for a zero time, which reads as a verdict on the key
		// rather than on the check that has not run. The sentence is whole because
		// the template no longer supplies "checked " in front of it, which read
		// "checked not checked yet".
		page.Checked = "not checked yet"
	}

	since, rangeKey := rangeParam(query.Get("range"), now)
	page.Range = rangeKey

	page.Result = "all"
	failuresOnly := false
	if query.Get("result") == "failures" {
		page.Result = "failures"
		failuresOnly = true
	}

	before := int64(0)
	if raw := query.Get("before"); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 {
			before = parsed
		}
	}

	// The readouts and the chart cover the same thirty days, and both come from
	// one series: the numbers above the chart are the bars added up, so the two
	// cannot tell different stories about the same month.
	series, seriesErr := u.srv.ledger.daily(site.Host, chartSince(now), now)
	if seriesErr == nil {
		page.Chart = buildChart(series)
	}

	accepted, refused := sumSeries(series)
	page.Readouts = siteReadouts(accepted, refused, seriesErr == nil)

	// The rail's own seven-day counts need summaries too. LastOKAt is an all-time
	// aggregate of the same statement, so the same map answers "Last success" here
	// without a second query - and it is the one readout that reaches past the
	// window, so it is appended rather than computed from the series.
	summaries, summaryErr := u.srv.ledger.summaries(summaryWindow(now))
	page.Common.Rail = buildRail(rt, states, summaries, summaryErr == nil, site.Host)

	lastOK := readout{Label: "Last success", Value: noValue}
	if summaryErr == nil {
		// The same form the tables use, not a date: one fact, one format. The
		// absolute goes in the readout's title, which is where the panel keeps the
		// exact value for every other timestamp too.
		word, stamp, ok := lastOKLabel(summaries[site.Host].LastOKAt, now)
		lastOK.Value = word
		if ok {
			lastOK.Title = stamp
		}
	}
	page.Readouts = append(page.Readouts, lastOK)

	// One extra row, so the page can say whether there is an older one without a
	// second count query.
	entries, err := u.srv.ledger.history(historyQuery{
		Host:         site.Host,
		Limit:        adminPageSize + 1,
		Since:        since,
		Before:       before,
		FailuresOnly: failuresOnly,
		Search:       page.Search,
	})
	if err != nil {
		page.Note = ledgerNote(err)
		u.render(w, "history", http.StatusOK, page)
		return
	}

	page.Ready = true
	if len(entries) > adminPageSize {
		entries = entries[:adminPageSize]
		if oldest := entries[len(entries)-1]; oldest.ID > 0 {
			page.OlderURL = historyURL(site.Host, page, fmt.Sprint(oldest.ID))
		}
	}

	page.Count = len(entries)
	for _, entry := range entries {
		page.Entries = append(page.Entries, ledgerRow{
			Path:   urlPath(entry.URL),
			URL:    entry.URL,
			Age:    ageForHumans(entry.SentAt, now),
			SentAt: entry.SentAt.Format(time.RFC3339),
			Result: resultLabel(entry.EngineStatus, entry.Reason),
			Tone:   statusTone(entry.EngineStatus, entry.Reason),
			Clause: engineClause(entry.Reason, entry.EngineStatus),
			Remote: remoteHost(entry.Remote),
			OK:     entry.Reason == "",
		})
	}

	u.render(w, "history", http.StatusOK, page)
}

// siteReadouts is the first three of the four readouts above the site chart: the
// same month said three ways. The fourth, Last success, is appended by the handler
// because it is the only one whose answer is all-time rather than windowed.
func siteReadouts(accepted, refused int, ready bool) []readout {
	sent := readout{Label: "Sent", Window: "30d", Value: noValue}
	acceptedReadout := readout{Label: "Accepted", Window: "30d", Value: noValue}
	refusedReadout := readout{Label: "Refused", Window: "30d", Value: noValue}

	if ready {
		sent.Value = strconv.Itoa(accepted + refused)
		acceptedReadout.Value = strconv.Itoa(accepted)
		refusedReadout.Value = strconv.Itoa(refused)
		if refused > 0 {
			refusedReadout.Tone = "bad"
		}
	}

	return []readout{sent, acceptedReadout, refusedReadout}
}

// urlPath is the part of a submission URL that tells one row from another.
//
// On a per-site page every row shares one origin, so its twenty-odd characters are
// printed fifty times for nothing while the path - the only part that differs - is
// pushed onto a second line. The full URL stays in the cell's title, which is where
// a reader looks when the path alone is not enough.
func urlPath(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		// Not an absolute URL this panel can take apart. Show what was recorded
		// rather than inventing a path for it: a hand-edited ledger is exactly the
		// case this function must not crash on.
		return raw
	}

	path := parsed.EscapedPath()
	if path == "" {
		path = "/"
	}
	if parsed.RawQuery != "" {
		path += "?" + parsed.RawQuery
	}

	return path
}

// remoteHost drops the ephemeral port from a caller address. The port is never
// the same twice and only makes the column wider.
func remoteHost(remote string) string {
	if host, _, err := net.SplitHostPort(remote); err == nil {
		return host
	}

	return remote
}

// coversLabel says what a key file's directory covers, in the words an operator
// thinks in. The scope is a derived path, and "/" alone reads like a bug.
func coversLabel(scope string) string {
	if scope == "" || scope == "/" {
		return "/ · every path on this host"
	}

	return scope + " · nothing outside it"
}

// historyURL rebuilds the current page's URL with one parameter changed, so the
// filters and the pager are plain links and the whole page is bookmarkable.
func historyURL(host string, page historyPage, before string) string {
	values := url.Values{}
	if page.Range != "" && page.Range != "7d" {
		values.Set("range", page.Range)
	}
	if page.Result == "failures" {
		values.Set("result", "failures")
	}
	if page.Search != "" {
		values.Set("q", page.Search)
	}
	if before != "" {
		values.Set("before", before)
	}

	target := "/admin/sites/" + host
	if encoded := values.Encode(); encoded != "" {
		target += "?" + encoded
	}

	return target
}

// renderError answers in the panel's own shell. A bare "404 page not found" in a
// panel looks like the panel is broken rather than like the address is wrong.
func (u *ui) renderError(w http.ResponseWriter, r *http.Request, status int, title, detail string) {
	rt := u.srv.rt.Load()
	states := u.srv.keyStatesSnapshot(rt)
	summaries, err := u.srv.ledger.summaries(summaryWindow(time.Now()))

	common := u.common(r, title)
	common.Rail = buildRail(rt, states, summaries, err == nil, "")

	u.render(w, "error", status, errorPage{
		Common: common,
		Title:  title,
		Detail: detail,
		Status: status,
	})
}

type errorPage struct {
	Common
	Title  string
	Detail string
	Status int
}

// Common is what every page's shell needs: the CSRF token for the sign-out form,
// the rail, the document's own title, and the endpoint the panel is talking to.
//
// Rail is nil on the login page and only there. A signed-out visitor is not owed
// the list of hosts this instance serves, and a rail beside a centred card is two
// layouts fighting over the same screen.
type Common struct {
	CSRF     string
	Page     string
	Version  string
	Sites    int
	Endpoint string
	Rail     *rail
}

func (u *ui) common(r *http.Request, page string) Common {
	session, _ := u.readSession(r)
	rt := u.srv.rt.Load()

	return Common{
		CSRF:     session.CSRF,
		Page:     page,
		Version:  version,
		Sites:    len(rt.sites),
		Endpoint: endpointHost(rt.cfg.IndexNowEndpoint),
	}
}

// endpointHost is the rail's version of the engine address: the host only, because
// the full URL is in the config and the rail's foot is one line.
//
// An empty endpoint falls back to the default the loader would have applied,
// because a footer that reads "endpoint" and then nothing is worse than no footer
// at all - and a Config built without going through parseConfig has no endpoint.
func endpointHost(endpoint string) string {
	if endpoint == "" {
		endpoint = defaultEndpoint
	}

	if parsed, err := url.Parse(endpoint); err == nil && parsed.Host != "" {
		return parsed.Host
	}

	return endpoint
}

// siteByHost finds a configured site by its canonical host.
func (rt *runtime) siteByHost(host string) *Site {
	for i := range rt.sites {
		if rt.sites[i].Host == host {
			return &rt.sites[i]
		}
	}

	return nil
}

// templateFuncs holds the one decision the templates are not allowed to make
// themselves: how a filter link is built.
//
// Everything else a template prints - the word for a status, the colour class for
// a key state, the value of a readout - is decided in the view models above, where
// it is Go and can be tested. A template function that maps a state to a word
// would be the same vocabulary in a second place, and the two would drift.
func templateFuncs() template.FuncMap {
	return template.FuncMap{
		// rangeURL builds a filter link, so every filter is a real href and every
		// view is bookmarkable.
		"rangeURL": func(host, span, result, search string) string {
			values := url.Values{}
			if span != "" && span != "7d" {
				values.Set("range", span)
			}
			if result == "failures" {
				values.Set("result", "failures")
			}
			if search != "" {
				values.Set("q", search)
			}

			target := "/admin/sites/" + host
			if encoded := values.Encode(); encoded != "" {
				target += "?" + encoded
			}

			return target
		},
	}
}
