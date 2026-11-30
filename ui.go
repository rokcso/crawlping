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
//   - No client-side state and no JSON API. The server renders HTML with
//     html/template and htmx swaps fragments in. That is not nostalgia: the panel
//     holds every site token server-side, so the less code that touches the DOM,
//     the less there is to get wrong. html/template escapes by context; a
//     hand-written innerHTML does not.
//   - The session is a signed cookie, not a row in a table. There is one operator
//     and no user list. The cookie carries its own expiry and its CSRF token,
//     signed with a key kept in the ledger's database. Changing the password
//     rotates that key, which invalidates every outstanding session - that is the
//     revocation story, and it is the right size for one person.
//   - Nothing here runs with unsafe-eval. htmx can evaluate attribute expressions,
//     and this panel does not use any of the features that need it: no hx-on, no
//     trigger filters, no js: values. That keeps a strict CSP possible, which is
//     worth more than the convenience those features offer.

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

// CSP for every admin response. script-src 'self' is possible only because the
// templates avoid every htmx feature that needs eval.
//
// frame-ancestors 'none' and base-uri 'none' close the two ways a page like this
// is usually abused: framed into someone else's site, or having its relative URLs
// rewritten by an injected <base>.
const adminCSP = "default-src 'self'; script-src 'self'; style-src 'self'; " +
	"img-src 'self' data:; connect-src 'self'; form-action 'self'; " +
	"frame-ancestors 'none'; base-uri 'none'; object-src 'none'"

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
// A browser is redirected to the form; an htmx request gets 401 with the login
// URL in a header instead, because swapping a whole login page into a fragment
// is not what the click asked for.
func (u *ui) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := u.readSession(r); !ok {
			if r.Header.Get("HX-Request") == "true" {
				w.Header().Set("HX-Redirect", "/admin/login")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}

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

	page := loginPage{Common: u.common(r, "login")}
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
			Common:    u.common(r, "login"),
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
			Common: u.common(r, "login"),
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

// ---------------------------------------------------------------- pages

// siteRow is one line of the sites page: the config, what is known about its key,
// and what the ledger remembers about it.
type siteRow struct {
	Host        string
	KeyState    keyState
	KeyDetail   string
	KeyLocation string
	PathScope   string
	TokenMask   string
	Attention   bool
	// Sends is the count inside the window the summary names, not a bare total.
	Sends      int
	Window     string
	LastAt     string
	LastTitle  string
	LastStatus int
	LastClause string
}

type sitesPage struct {
	Common
	Rows         []siteRow
	Total        int
	Attention    int
	HistoryReady bool
	HistoryNote  string
}

// summaryWindow is the period the sites page counts over. Seven days answers "is
// this being used lately" without the number swinging on a single evening.
const summaryWindow = 7 * 24 * time.Hour

func (u *ui) handleSites(w http.ResponseWriter, r *http.Request) {
	rt := u.srv.rt.Load()
	states := u.srv.keyStatesSnapshot(rt)
	now := time.Now()

	page := sitesPage{
		Common: u.common(r, "sites"),
		Total:  len(rt.sites),
	}

	summaries, err := u.srv.ledger.summaries(summaryWindow)
	if err != nil {
		// Not fatal: the panel still shows the configuration, which is half of
		// what it is for, and says why the other half is missing.
		page.HistoryNote = "the submission ledger is not available: " + err.Error()
	} else {
		page.HistoryReady = true
	}

	for _, site := range rt.sites {
		row := siteRow{
			Host:        site.Host,
			KeyLocation: site.KeyLocation,
			PathScope:   site.PathScope,
			TokenMask:   maskedToken(site.Token),
			KeyState:    keyStatePending,
			Window:      "7d",
		}

		if record, known := states[site.Host]; known {
			row.KeyState = record.State
			// The engine's own explanation, reduced to a clause. A failed key with
			// no explanation is the one case where the row cannot say why, and
			// that is worth flagging rather than leaving blank.
			row.KeyDetail = keyClause(record.Detail)
		}

		if summary, known := summaries[site.Host]; known {
			row.Sends = summary.Sends
			row.LastAt = ageForHumans(summary.LastAt, now)
			row.LastTitle = summary.LastAt.Format(time.RFC3339)
			row.LastStatus = summary.LastStatus
			row.LastClause = engineClause(summary.LastReason, summary.LastStatus)
		}

		// One row needs attention when its key is known bad, or when its last
		// submission was refused by the engine. A pending key is not attention: it
		// is a check that has not finished.
		row.Attention = row.KeyState == keyStateFailed || summaryFailed(summaryFor(summaries, site.Host))
		if row.Attention {
			page.Attention++
		}

		page.Rows = append(page.Rows, row)
	}

	// Sorted by host and left that way. A list that reorders itself is a list you
	// have to re-read; attention is carried by the summary line and the row's edge.
	sort.Slice(page.Rows, func(i, j int) bool { return page.Rows[i].Host < page.Rows[j].Host })

	u.render(w, "sites", http.StatusOK, page)
}

// summaryFor is the map lookup with a zero value, so the attention test reads as
// one expression rather than two branches.
func summaryFor(summaries map[string]hostSummary, host string) hostSummary {
	return summaries[host]
}

// summaryFailed reports whether the last submission to this host was refused.
// An accepted batch has an empty reason, so this is the same test the ledger uses.
func summaryFailed(summary hostSummary) bool {
	return summary.LastReason != ""
}

type historyPage struct {
	Common
	Host      string
	Entries   []ledgerRow
	Count     int
	Ready     bool
	Note      string
	KeyState  keyState
	KeyDetail string
	KeyFile   string
	Covers    string
	TokenMask string
	// Filters, so the toolbar can show which one is on.
	Range    string
	Result   string
	Search   string
	OlderURL string
}

// ledgerRow is one row as the page shows it. Timestamps are formatted here rather
// than in the template so there is one format and it is UTC; the relative form is
// what a reader scans.
type ledgerRow struct {
	URL        string
	Age        string
	SentAt     string
	Status     int
	Clause     string
	Remote     string
	Raw        string
	OK         bool
	NeedsRaw   bool
	ReasonWord string
}

// rangeParam turns the range segment into a lower bound for the query.
func rangeParam(value string, now time.Time) (time.Time, string) {
	switch value {
	case "24h":
		return now.Add(-24 * time.Hour), "24h"
	case "30d":
		return now.Add(-30 * 24 * time.Hour), "30d"
	case "all":
		return time.Time{}, "all"
	default:
		return now.Add(-7 * 24 * time.Hour), "7d"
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

	query := r.URL.Query()
	page := historyPage{
		Common:    u.common(r, "history"),
		Host:      site.Host,
		KeyFile:   site.KeyLocation,
		Covers:    coversLabel(site.PathScope),
		TokenMask: maskedToken(site.Token),
		Search:    strings.TrimSpace(query.Get("q")),
	}

	if record, known := u.srv.keyStatesSnapshot(rt)[site.Host]; known {
		page.KeyState = record.State
		page.KeyDetail = keyClause(record.Detail)
	} else {
		page.KeyState = keyStatePending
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
		page.Note = "the submission ledger is not available: " + err.Error()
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
		row := ledgerRow{
			URL:    entry.URL,
			Age:    ageForHumans(entry.SentAt, now),
			SentAt: entry.SentAt.Format(time.RFC3339),
			Status: entry.EngineStatus,
			Clause: engineClause(entry.Reason, entry.EngineStatus),
			Remote: remoteHost(entry.Remote),
			OK:     entry.Reason == "",
		}
		// The raw payload is only offered where there is one: an accepted batch
		// has no body worth opening, and a disclosure that is always empty is
		// noise in every row.
		if entry.Reason != "" && entry.Reason != reasonEngineError {
			row.NeedsRaw = true
		}
		page.Entries = append(page.Entries, row)
	}

	u.render(w, "history", http.StatusOK, page)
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
		return "/ — every path on this host"
	}

	return scope + " — nothing outside it"
}

// historyURL rebuilds the current page's URL with one parameter changed, so the
// toolbar and the pager are plain links and the whole page is bookmarkable.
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
	u.render(w, "error", status, errorPage{
		Common: u.common(r, "error"),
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
// the current page for the nav, and the footer's one-line summary.
type Common struct {
	CSRF     string
	Page     string
	Version  string
	Sites    int
	Endpoint string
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

// endpointHost is the footer's version of the engine address: the host only,
// because the full URL is in the config and the footer is one line.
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

// templateFuncs are the few decisions the templates are not allowed to make
// themselves: which tone a state or a status deserves, and how a filter link is
// built. Keeping them here means the vocabulary lives in Go, where it is tested,
// and not in a template where it would be string comparison forever.
func templateFuncs() template.FuncMap {
	return template.FuncMap{
		// tone maps a key state to its colour class. Healthy is deliberately the
		// plain ink tone: colour in this panel means something is wrong.
		"tone": func(state keyState) string {
			switch state {
			case keyStateVerified:
				return "ok"
			case keyStateFailed:
				return "bad"
			default:
				return "unknown"
			}
		},
		// statusTone maps an engine status to its colour class.
		"statusTone": func(status int) string {
			switch {
			case status == http.StatusOK, status == http.StatusAccepted:
				return "ok"
			case status == http.StatusTooManyRequests, status == http.StatusServiceUnavailable:
				return "warn"
			case status >= 400:
				return "bad"
			default:
				return "unknown"
			}
		},
		// rangeURL builds a toolbar link, so every filter is a real href and the
		// page works without JavaScript.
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
