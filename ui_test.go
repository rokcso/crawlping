package main

// What the panel has to be trusted for, tested where it is cheap: nobody without
// a session reads a page, a cross-origin or tokenless POST does nothing, a URL
// that contains markup is escaped rather than rendered, and no template gains a
// feature that needs eval.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// testUI builds a panel over a server with one site and a working ledger, with a
// known password already set.
func testUI(t *testing.T) (*ui, *server, string) {
	t.Helper()

	const password = "correct-horse-battery-staple"

	engine := newFakeEngine(t, 200)
	srv := newTestServer(t, engine)
	srv.ledger = testLedger(t, 90*24*time.Hour)

	hash, err := hashPassword(password)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if err := srv.ledger.setSetting(settingAdminPassword, hash); err != nil {
		t.Fatalf("store password: %v", err)
	}
	// A fixed session key keeps the tests deterministic; the real one is random.
	if err := srv.ledger.setSetting(settingSessionKey, strings.Repeat("ab", 32)); err != nil {
		t.Fatalf("store session key: %v", err)
	}

	panel, err := newUI(srv, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newUI: %v", err)
	}

	return panel, srv, password
}

// signIn posts the login form and returns the session cookie it set.
func signIn(t *testing.T, panel *ui, password string) *http.Cookie {
	t.Helper()

	form := url.Values{"password": {password}}
	req := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://"+req.Host)

	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)

	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("login: status = %d, want 303 (%s)", recorder.Code, recorder.Body.String())
	}

	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Value != "" {
			return cookie
		}
	}

	t.Fatal("login set no session cookie")

	return nil
}

func TestAdminRequiresASession(t *testing.T) {
	panel, _, _ := testUI(t)

	// The unknown path is behind the same guard: its 404 renders in the shell, and the
	// shell carries the rail, which names every host this instance serves.
	for _, path := range []string{"/admin/sites", "/admin/sites/example.com", "/admin/sitez"} {
		recorder := httptest.NewRecorder()
		panel.routes().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))

		if recorder.Code != http.StatusSeeOther {
			t.Fatalf("%s without a session: status = %d, want a redirect to the form", path, recorder.Code)
		}
		if got := recorder.Header().Get("Location"); got != "/admin/login" {
			t.Fatalf("%s redirected to %q, want /admin/login", path, got)
		}
	}
}

func TestAdminRejectsAWrongPassword(t *testing.T) {
	panel, _, _ := testUI(t)

	form := url.Values{"password": {"not-the-password"}}
	req := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://"+req.Host)

	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)

	// 401, and the page must not say whether the password was close, whether a
	// user exists, or anything else a guesser could use.
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", recorder.Code)
	}
	if len(recorder.Result().Cookies()) != 0 {
		t.Fatal("a failed login still set a cookie")
	}
	if strings.Contains(recorder.Body.String(), "correct-horse") {
		t.Fatal("the page echoed the attempted password")
	}
}

func TestAdminRefusesACrossOriginLogin(t *testing.T) {
	panel, _, password := testUI(t)

	form := url.Values{"password": {password}}
	req := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")

	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)

	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", recorder.Code)
	}
}

func TestAdminRefusesUnsafeRequestsWithoutOriginMetadata(t *testing.T) {
	// Every browser sends Origin on a POST. A request without one did not come
	// from this panel's form, so it is refused rather than assumed friendly.
	panel, _, password := testUI(t)

	cookie := signIn(t, panel, password)

	form := url.Values{"csrf": {"whatever"}}
	req := httptest.NewRequest(http.MethodPost, "/admin/logout", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)

	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)

	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 for a POST with no Origin", recorder.Code)
	}
}

func TestAdminRefusesAPostWithAStaleCSRFToken(t *testing.T) {
	panel, srv, password := testUI(t)
	cookie := signIn(t, panel, password)

	form := url.Values{"csrf": {"not-the-token"}}
	req := httptest.NewRequest(http.MethodPost, "/admin/logout", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://"+req.Host)
	req.AddCookie(cookie)

	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)

	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 for a bad csrf token", recorder.Code)
	}
	_ = srv
}

func TestAdminSessionCookieIsSignedAndExpires(t *testing.T) {
	panel, _, password := testUI(t)
	cookie := signIn(t, panel, password)

	// The value is payload.signature; flipping one character of the payload must
	// invalidate it, or the signature is not being checked.
	tampered := *cookie
	tampered.Value = "x" + cookie.Value[1:]

	req := httptest.NewRequest(http.MethodGet, "/admin/sites", nil)
	req.AddCookie(&tampered)

	if _, ok := panel.readSession(req); ok {
		t.Fatal("a tampered cookie was accepted")
	}

	// The cookie attributes matter as much as the signature: HttpOnly keeps it
	// away from scripts, and Strict keeps a cross-site form from carrying it.
	if !cookie.HttpOnly {
		t.Fatal("session cookie is not HttpOnly")
	}
	if cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("SameSite = %v, want Strict", cookie.SameSite)
	}

	// An expired payload with a valid signature is still spent.
	expired := adminSession{Expires: time.Now().Add(-time.Minute).Unix(), CSRF: "abc"}
	if _, ok := panel.readSession(withSession(t, expired, panel.key)); ok {
		t.Fatal("an expired session was accepted")
	}
}

func TestAdminChangeOfPasswordInvalidatesSessions(t *testing.T) {
	// Rotating the session key is the revocation story for a panel with one
	// operator, so it has to actually revoke.
	panel, srv, password := testUI(t)
	cookie := signIn(t, panel, password)

	req := httptest.NewRequest(http.MethodGet, "/admin/sites", nil)
	req.AddCookie(cookie)
	if _, ok := panel.readSession(req); !ok {
		t.Fatal("a fresh session was not accepted")
	}

	// What `admin set-password` does: a new hash and a cleared key.
	if err := srv.ledger.setSetting(settingAdminPassword, "reset"); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if err := srv.ledger.setSetting(settingSessionKey, strings.Repeat("cd", 32)); err != nil {
		t.Fatalf("rotate: %v", err)
	}

	// The key is read when the panel is built, so the restart that
	// `admin set-password` asks for is what makes the rotation effective - and it
	// has to be effective.
	restarted, err := newUI(srv, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("rebuilt panel: %v", err)
	}

	if _, ok := restarted.readSession(req); ok {
		t.Fatal("a session outlived the password change it was meant to be revoked by")
	}
}

func TestAdminSitesPageListsEveryConfiguredHost(t *testing.T) {
	// The overview answers "is anything wrong, and where" - so every configured
	// host is on it, linked to its own page, with the verdict word the last
	// submission earned.
	panel, srv, password := testUI(t)
	cookie := signIn(t, panel, password)

	srv.ledger.record("example.com", []string{"https://example.com/a"}, time.Now(), 200, "", "10.0.0.1:1")

	req := httptest.NewRequest(http.MethodGet, "/admin/sites", nil)
	req.AddCookie(cookie)

	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}

	body := recorder.Body.String()
	// The verdict is a word and a code, never the raw number on its own: an
	// operator scans the word and indexes on the code.
	for _, want := range []string{
		"example.com",
		"/admin/sites/example.com",
		"accepted 200",
		"Sent 7d",
		"Last success",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("the page never mentions %q:\n%s", want, body)
		}
	}

	// The mask is not on this page: docs/UI.md keeps it on the site page behind a
	// disclosure, which is the difference between a table of six facts and a table
	// of five. The full token must not be anywhere at all.
	if strings.Contains(body, testToken) {
		t.Fatal("the full site token is on the page")
	}
	if strings.Contains(body, maskedToken(testToken)) {
		t.Fatal("the token mask belongs on the site page, not in the overview table")
	}
}

func TestAdminSitePageCarriesTheMaskedTokenUnderADisclosure(t *testing.T) {
	// The one place the token appears, and only as a mask: the panel is a screen
	// someone may share, and the mask never widens.
	panel, _, password := testUI(t)
	cookie := signIn(t, panel, password)

	req := httptest.NewRequest(http.MethodGet, "/admin/sites/example.com", nil)
	req.AddCookie(cookie)

	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)

	body := recorder.Body.String()
	if strings.Contains(body, testToken) {
		t.Fatal("the full site token is on the page")
	}
	if !strings.Contains(body, maskedToken(testToken)) {
		t.Fatalf("the masked token is missing from the site page:\n%s", body)
	}
	if !strings.Contains(body, "<summary>Configuration</summary>") {
		t.Fatal("the configuration facts are not behind a disclosure")
	}
}

func TestAdminHistoryPageEscapesTheURL(t *testing.T) {
	// A recorded URL is attacker-supplied in the sense that it is supplied by
	// whoever configured the caller. html/template is the reason this is a test
	// and not an incident.
	panel, srv, password := testUI(t)
	cookie := signIn(t, panel, password)

	const hostile = "https://example.com/<script>alert(1)</script>"
	srv.ledger.record("example.com", []string{hostile}, time.Now(), 200, "", "")

	req := httptest.NewRequest(http.MethodGet, "/admin/sites/example.com", nil)
	req.AddCookie(cookie)

	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}

	body := recorder.Body.String()
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Fatal("the recorded URL was rendered as markup")
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Fatalf("the URL was not escaped:\n%s", body)
	}
}

func TestAdminHistoryPageRefusesAnUnconfiguredHost(t *testing.T) {
	panel, _, password := testUI(t)
	cookie := signIn(t, panel, password)

	req := httptest.NewRequest(http.MethodGet, "/admin/sites/elsewhere.example", nil)
	req.AddCookie(cookie)

	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)

	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 for a host this instance does not serve", recorder.Code)
	}
}

func TestAdminSaysWhenTheLedgerIsMissing(t *testing.T) {
	// The panel is config + history. Without the ledger it still shows the config
	// and says which half is missing, rather than looking empty.
	engine := newFakeEngine(t, 200)
	srv := newTestServer(t, engine)
	srv.ledger = testLedger(t, 90*24*time.Hour)

	hash, err := hashPassword("correct-horse-battery-staple")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if err := srv.ledger.setSetting(settingAdminPassword, hash); err != nil {
		t.Fatalf("store password: %v", err)
	}

	panel, err := newUI(srv, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newUI: %v", err)
	}

	cookie := signIn(t, panel, "correct-horse-battery-staple")
	srv.ledger = nil

	req := httptest.NewRequest(http.MethodGet, "/admin/sites", nil)
	req.AddCookie(cookie)

	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 even without a ledger", recorder.Code)
	}

	body := recorder.Body.String()
	if !strings.Contains(body, "ledger is not available") {
		t.Fatalf("the page does not say the ledger is missing:\n%s", body)
	}
	// The configuration half is still the answer to "what is configured", so it
	// renders: losing the database must not empty the page.
	if !strings.Contains(body, "example.com") {
		t.Fatalf("the page lost the configured hosts when the ledger went:\n%s", body)
	}
	// And no fabricated zero where the answer is unknown: the readouts and the
	// cells that would have come from the ledger print —.
	if !strings.Contains(body, "—") {
		t.Fatalf("an unreadable count is not shown as unknown:\n%s", body)
	}
	if strings.Contains(body, "<svg") {
		t.Fatalf("the page drew a chart it cannot back up:\n%s", body)
	}
}

func TestAdminPagesCarryAStrictCSP(t *testing.T) {
	panel, _, password := testUI(t)
	cookie := signIn(t, panel, password)

	req := httptest.NewRequest(http.MethodGet, "/admin/sites", nil)
	req.AddCookie(cookie)

	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)

	policy := recorder.Header().Get("Content-Security-Policy")
	// default-src 'none' is only affordable because no page loads a script: the
	// panel is HTML and one stylesheet, and it is opened when something else is
	// broken.
	for _, want := range []string{"default-src 'none'", "style-src 'self'", "font-src 'self'", "img-src 'self' data:", "form-action 'self'", "frame-ancestors 'none'", "object-src 'none'", "base-uri 'none'"} {
		if !strings.Contains(policy, want) {
			t.Fatalf("CSP is missing %q: %s", want, policy)
		}
	}
	for _, forbidden := range []string{"unsafe-inline", "unsafe-eval", "script-src"} {
		if strings.Contains(policy, forbidden) {
			t.Fatalf("CSP still names %q, and nothing on any page needs it: %s", forbidden, policy)
		}
	}
}

// withSession builds a request carrying a session signed with key.
func withSession(t *testing.T, session adminSession, key []byte) *http.Request {
	t.Helper()

	payload, err := json.Marshal(session)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	encoded := base64.RawURLEncoding.EncodeToString(payload)
	value := encoded + "." + base64.RawURLEncoding.EncodeToString(sign(key, []byte(encoded)))

	req := httptest.NewRequest(http.MethodGet, "/admin/sites", nil)
	req.AddCookie(&http.Cookie{Name: adminCookieNamePlain, Value: value})

	return req
}

func TestAdminLoginPageUsesTheHostCookieOnlyOverTLS(t *testing.T) {
	// A __Host- cookie is dropped by the browser unless it is Secure, so a panel
	// reached over plain loopback has to use the plain name - otherwise the login
	// appears to succeed and no session is ever sent back.
	panel, _, _ := testUI(t)

	plain := httptest.NewRequest(http.MethodGet, "/admin/login", nil)
	if got := panel.cookieName(plain); got != adminCookieNamePlain {
		t.Fatalf("over plain http the cookie is %q, want %q", got, adminCookieNamePlain)
	}

	// Behind a Tunnel the process only ever sees http, so the header is what says
	// the browser used https.
	proxied := httptest.NewRequest(http.MethodGet, "/admin/login", nil)
	proxied.Header.Set("X-Forwarded-Proto", "https")
	if got := panel.cookieName(proxied); got != adminCookieName {
		t.Fatalf("behind an https proxy the cookie is %q, want %q", got, adminCookieName)
	}
}

func TestAdminSetPasswordWritesAHashAndRotatesTheKey(t *testing.T) {
	// The command is the only way a panel gets its first password, so what it
	// writes has to be exactly what the login form will check.
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	dbPath := filepath.Join(dir, "crawlping.db")

	body := fmt.Sprintf(`listen: "127.0.0.1:0"
db_path: %q
admin_listen: "127.0.0.1:9"

sites:
  - host: example.com
    indexnow_key: %s
    token: %s
`, dbPath, testFixtureKey(), testToken)
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var out bytes.Buffer
	if err := runAdminSetPassword(strings.NewReader("correct-horse-battery\ncorrect-horse-battery\n"), &out, configPath); err != nil {
		t.Fatalf("set-password: %v", err)
	}

	opened, err := openLedger(dbPath, 0, nil)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	defer opened.close()

	hash, err := opened.setting(settingAdminPassword)
	if err != nil || hash == "" {
		t.Fatalf("no password hash written: %q %v", hash, err)
	}

	ok, needsRehash, err := verifyPassword(hash, "correct-horse-battery")
	if err != nil || !ok || needsRehash {
		t.Fatalf("the written hash does not verify: ok=%v rehash=%v err=%v", ok, needsRehash, err)
	}

	// A blank session key is what "rotate" means: the panel mints a new one on
	// the next build, and every cookie signed with the old one stops verifying.
	key, err := opened.setting(settingSessionKey)
	if err != nil {
		t.Fatalf("read key: %v", err)
	}
	if key != "" {
		t.Fatalf("session key was not cleared: %q", key)
	}
}

func TestAdminSetPasswordRefusesAMismatchAndWritesNothing(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	dbPath := filepath.Join(dir, "crawlping.db")

	body := fmt.Sprintf(`listen: "127.0.0.1:0"
db_path: %q

sites:
  - host: example.com
    indexnow_key: %s
    token: %s
`, dbPath, testFixtureKey(), testToken)
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var out bytes.Buffer
	err := runAdminSetPassword(strings.NewReader("correct-horse-battery\nsomething-else-entirely\n"), &out, configPath)
	if err == nil {
		t.Fatal("a mismatched confirmation was accepted")
	}
	if !strings.Contains(err.Error(), "do not match") {
		t.Fatalf("error does not say what went wrong: %v", err)
	}

	opened, openErr := openLedger(dbPath, 0, nil)
	if openErr != nil {
		t.Fatalf("open ledger: %v", openErr)
	}
	defer opened.close()

	if hash, _ := opened.setting(settingAdminPassword); hash != "" {
		t.Fatal("a password was written despite the mismatch")
	}
}

func TestAdminSetPasswordNeedsAPlaceToStore(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")

	body := fmt.Sprintf(`listen: "127.0.0.1:0"

sites:
  - host: example.com
    indexnow_key: %s
    token: %s
`, testFixtureKey(), testToken)
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var out bytes.Buffer
	err := runAdminSetPassword(strings.NewReader("correct-horse-battery\ncorrect-horse-battery\n"), &out, configPath)
	if err == nil {
		t.Fatal("set-password succeeded without db_path")
	}
	if !strings.Contains(err.Error(), "db_path") {
		t.Fatalf("the error does not name the setting to add: %v", err)
	}
}

// ---------------------------------------------------------------- design contract

// appPalette reads the colour tokens out of app.css, one theme at a time.
//
// It parses the file instead of restating the values, which is the whole point:
// a test that hard-coded the hexes would pass while the stylesheet drifted.
func appPalette(t *testing.T, dark bool) map[string]string {
	t.Helper()

	body, err := os.ReadFile("static/app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}

	// The dark block is an @media rule; the light values are in the first :root.
	source := string(body)
	if dark {
		at := strings.Index(source, "prefers-color-scheme: dark")
		if at < 0 {
			t.Fatal("app.css has no dark theme")
		}
		source = source[at:]
	}

	open := strings.Index(source, ":root {")
	if open < 0 {
		t.Fatal("app.css has no :root block")
	}
	close := strings.Index(source[open:], "}")
	if close < 0 {
		t.Fatal("unterminated :root block")
	}

	tokens := make(map[string]string)
	rule := regexp.MustCompile(`(--[a-z-]+):\s*(#[0-9a-fA-F]{6})`)
	for _, match := range rule.FindAllStringSubmatch(source[open:open+close], -1) {
		tokens[match[1]] = match[2]
	}

	return tokens
}

func relativeLuminance(hex string) float64 {
	channel := func(at int) float64 {
		value, _ := strconv.ParseInt(hex[at:at+2], 16, 32)
		c := float64(value) / 255
		if c <= 0.03928 {
			return c / 12.92
		}
		return math.Pow((c+0.055)/1.055, 2.4)
	}

	return 0.2126*channel(1) + 0.7152*channel(3) + 0.0722*channel(5)
}

func contrastRatio(a, b string) float64 {
	la, lb := relativeLuminance(a), relativeLuminance(b)
	high, low := math.Max(la, lb), math.Min(la, lb)

	return (high + 0.05) / (low + 0.05)
}

func TestAdminPaletteHasContrast(t *testing.T) {
	// The colour table in docs/UI.md states a measured ratio for every token, on
	// both surfaces it is painted on, in both themes. This recomputes all of them
	// from app.css, so the claim cannot quietly stop being true: a later "nicer"
	// hex is a red build.
	for _, theme := range []struct {
		name string
		dark bool
	}{{"light", false}, {"dark", true}} {
		t.Run(theme.name, func(t *testing.T) {
			tokens := appPalette(t, theme.dark)

			// The surfaces themselves, and the decoration tokens that are not
			// text and so are not held to 4.5:1.
			for _, name := range []string{"--canvas", "--panel", "--well", "--raise", "--line", "--control"} {
				if _, known := tokens[name]; !known {
					t.Fatalf("%s is missing from the %s theme", name, theme.name)
				}
			}

			// Text a reader must read at 11 to 14px: 4.5:1 minimum, on the panel
			// and on the canvas, because a rail item sits on one and a readout on
			// the other.
			for _, name := range []string{"--ink", "--body", "--mute", "--ok", "--warn", "--bad"} {
				value := tokens[name]
				for _, surface := range []string{"--panel", "--canvas"} {
					if got := contrastRatio(value, tokens[surface]); got < 4.5 {
						t.Fatalf("%s on %s is %.2f:1 in %s, want at least 4.5", name, surface, got, theme.name)
					}
				}
			}

			// --line is decoration and is allowed to be faint: it separates rows,
			// and it must never be the only thing bounding a control. --control
			// does that instead, at the 3:1 WCAG asks of a control boundary.
			if got := contrastRatio(tokens["--control"], tokens["--panel"]); got < 3 {
				t.Fatalf("--control on --panel is %.2f:1 in %s, want at least 3 to bound a control", got, theme.name)
			}
		})
	}
}

func TestAdminAgeForHumans(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		at   time.Time
		want string
	}{
		{at: time.Time{}, want: "never"},
		{at: now.Add(-30 * time.Second), want: "just now"},
		{at: now.Add(-3 * time.Minute), want: "3m ago"},
		{at: now.Add(-2 * time.Hour), want: "2h ago"},
		{at: now.Add(-5 * 24 * time.Hour), want: "5d ago"},
		// Past a week the form stays relative, because a readout at 26px cannot hold
		// a date and because one fact written two ways reads as two facts.
		{at: now.Add(-10 * 24 * time.Hour), want: "1w ago"},
		{at: now.Add(-27 * 24 * time.Hour), want: "3w ago"},
		{at: now.Add(-40 * 24 * time.Hour), want: "1mo ago"},
		{at: now.Add(-100 * 24 * time.Hour), want: "3mo ago"},
		{at: now.Add(-400 * 24 * time.Hour), want: "1y ago"},
		// A row written by a process whose clock is ahead is not negative age.
		{at: now.Add(time.Minute), want: "just now"},
	}

	for _, testCase := range cases {
		if got := ageForHumans(testCase.at, now); got != testCase.want {
			t.Fatalf("ageForHumans(%v) = %q, want %q", testCase.at, got, testCase.want)
		}
	}
}

func TestAdminShellCarriesTheFooterOnEveryPage(t *testing.T) {
	// The shell's foot is where the endpoint, the version and the way out live. It
	// has to be populated by every page: the signed-in pages carry it in the rail,
	// and the login page - the one a signed-out reader sees, with no rail - carries
	// it as a footer under the card. It once said "0 sites" and an empty endpoint
	// there, because the page was rendered with an empty struct.
	panel, _, password := testUI(t)

	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/admin/login", nil))

	body := recorder.Body.String()
	if !strings.Contains(body, "<footer") {
		t.Fatalf("the login page has no footer:\n%s", body)
	}
	if !strings.Contains(body, "1 site") && !strings.Contains(body, "1 sites") {
		t.Fatalf("the login page footer does not report the site count:\n%s", body)
	}
	if !strings.Contains(body, "api.indexnow.org") {
		t.Fatalf("the login page footer does not name the endpoint:\n%s", body)
	}
	if !strings.Contains(body, version) {
		t.Fatalf("the login page footer does not name the version:\n%s", body)
	}

	// And the signed-in pages, where the foot is the rail's: endpoint, version, and
	// the only form in the panel.
	cookie := signIn(t, panel, password)
	req := httptest.NewRequest(http.MethodGet, "/admin/sites", nil)
	req.AddCookie(cookie)

	signedIn := httptest.NewRecorder()
	panel.routes().ServeHTTP(signedIn, req)

	page := signedIn.Body.String()
	for _, want := range []string{`class="rail-foot"`, "api.indexnow.org", `action="/admin/logout"`} {
		if !strings.Contains(page, want) {
			t.Fatalf("the sites page foot is missing %q:\n%s", want, page)
		}
	}
}

func TestAdminKeyClauseIsReadable(t *testing.T) {
	// The stored detail is a Go error chain. Left alone it truncates mid-URL in a
	// table cell, which hides the only distinction that matters: unreachable
	// versus present-but-wrong.
	cases := map[string]string{
		`key file unreachable: fetch key file: Get "https://shop.example.org/k.txt": EOF`: "could not be fetched",
		"key file rejected: key file does not match indexnow_key":                         "file holds something else",
		"key file rejected: key file returned 404":                                        "file is missing (404)",
		"key file rejected: key file returned 403":                                        "fetch was refused (403)",
		"key file unreachable: fetch key file: context canceled":                          "could not be fetched",
	}

	// Nothing to say about a key that has no recorded detail.
	if got := keyClause(""); got != "" {
		t.Fatalf("keyClause(\"\") = %q, want nothing", got)
	}

	for detail, want := range cases {
		got := keyClause(detail)
		if got != want {
			t.Fatalf("keyClause(%q) = %q, want %q", detail, got, want)
		}
	}
}

// ---------------------------------------------------------------- the redesign

// renderedSites returns the sites page as a signed-in reader gets it.
func renderedSites(t *testing.T, setup func(*ledger)) string {
	t.Helper()

	panel, srv, password := testUI(t)
	cookie := signIn(t, panel, password)
	setup(srv.ledger)

	req := httptest.NewRequest(http.MethodGet, "/admin/sites", nil)
	req.AddCookie(cookie)

	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}

	return recorder.Body.String()
}

// chartRects pulls every bar out of a rendered page, by class and geometry.
func chartRects(t *testing.T, body string) []struct {
	class               string
	x, y, width, height int
} {
	t.Helper()

	rect := regexp.MustCompile(`<rect class="bar([^"]*)" x="(\d+)" y="(\d+)" width="(\d+)" height="(\d+)"`)
	match := rect.FindAllStringSubmatch(body, -1)
	if len(match) == 0 {
		t.Fatalf("no bars in the page:\n%s", body)
	}

	out := make([]struct {
		class               string
		x, y, width, height int
	}, 0, len(match))

	for _, m := range match {
		numbers := make([]int, 4)
		for i := range numbers {
			value, err := strconv.Atoi(m[i+2])
			if err != nil {
				t.Fatalf("bar geometry %q is not a number", m[i+2])
			}
			numbers[i] = value
		}
		out = append(out, struct {
			class               string
			x, y, width, height int
		}{m[1], numbers[0], numbers[1], numbers[2], numbers[3]})
	}

	return out
}

func TestAdminChartDrawsOneBoundedBarPerDay(t *testing.T) {
	// The panel used to have no time axis at all: it held a database of timestamped
	// rows and drew none of it. The chart is the answer, and its geometry has to be
	// trustworthy without a browser: 30 days, every bar inside the frame, every bar
	// standing on the baseline, and the refused portion stacked above the accepted
	// one rather than beside it.
	body := renderedSites(t, func(opened *ledger) {
		at := time.Now()
		opened.record("example.com", []string{"https://example.com/a"}, at, 200, "", "")
		opened.record("example.com", []string{"https://example.com/b"}, at, 200, "", "")
		opened.record("example.com", []string{"https://example.com/c"}, at, 200, "", "")
		opened.record("example.com", []string{"https://example.com/d"}, at, 403, reasonKeyRejected, "")
		// One day in the middle with nothing, which has to read as a fact (a stub)
		// rather than as missing data.
		opened.record("example.com", []string{"https://example.com/e"}, at.AddDate(0, 0, -5), 200, "", "")
	})

	if !strings.Contains(body, `viewBox="0 0 720 80"`) || !strings.Contains(body, `role="img"`) {
		t.Fatalf("the chart is not the inline, labelled SVG the document describes:\n%s", body)
	}

	bars := chartRects(t, body)
	slots := make(map[int]bool)
	for _, bar := range bars {
		var accepted *struct {
			class               string
			x, y, width, height int
		}
		if strings.Contains(bar.class, "refused") {
			// A refused segment stands exactly on top of the accepted one in the
			// same slot.
			for i := range bars {
				if bars[i].x == bar.x && !strings.Contains(bars[i].class, "refused") {
					accepted = &bars[i]
				}
			}
			if accepted == nil {
				t.Fatalf("a refused segment has no accepted bar under it: %+v", bar)
			}
			if bar.y+bar.height != accepted.y {
				t.Fatalf("the refused segment does not rest on the accepted bar: %+v above %+v", bar, *accepted)
			}
			continue
		}

		// Every accepted bar stands on the baseline, stub or not.
		if bar.y+bar.height != 76 {
			t.Fatalf("a bar does not stand on the baseline: %+v", bar)
		}
		if bar.y < 2 {
			t.Fatalf("a bar overflows the top of the frame: %+v", bar)
		}
		slots[bar.x] = true
	}

	if len(slots) != chartDays {
		t.Fatalf("the chart drew %d days, want %d", len(slots), chartDays)
	}

	// Three accepted and one refused today; the busiest day is what the scale is
	// built from, so today's bar is the tallest and carries both counts in words.
	if !strings.Contains(body, "4 accepted · 1 refused") && !strings.Contains(body, "3 accepted · 1 refused") {
		t.Fatalf("no bar explains itself with its own counts:\n%s", body)
	}
	if !strings.Contains(body, `class="bar stub"`) {
		t.Fatal("a day with nothing is not drawn as a stub, so it reads as missing data")
	}
	// The bars are normalised against the busiest day, so the legend names it: a
	// chart with no scale answers "which is tallest" and not "how many".
	if !strings.Contains(body, "busiest day 4 · thirty days") {
		t.Fatalf("the legend does not state the scale the bars use:\n%s", body)
	}
	// The series is summarised for a reader who cannot hover a bar.
	if !strings.Contains(body, `aria-label="`) || !strings.Contains(body, "one bar per day") {
		t.Fatalf("the chart has no summary label:\n%s", body)
	}
}

func TestAdminLeavesTheChartOutRatherThanDrawingAnEmptyMonth(t *testing.T) {
	// Thirty empty bars assert "nothing was sent for a month", which is a claim an
	// instance without a ledger has no basis for. The chart is left out and the
	// notice says why.
	body := renderedSites(t, func(opened *ledger) {
		opened.record("example.com", []string{"https://example.com/a"}, time.Now(), 200, "", "")
	})

	// The same page, rendered with no ledger at all.
	panel, srv, password := testUI(t)
	cookie := signIn(t, panel, password)
	srv.ledger = nil

	req := httptest.NewRequest(http.MethodGet, "/admin/sites", nil)
	req.AddCookie(cookie)
	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)
	missing := recorder.Body.String()

	if strings.Contains(missing, "<svg") {
		t.Fatalf("the page drew a chart it cannot back up:\n%s", missing)
	}
	// And with the ledger present, the chart is there: the omission above is the
	// ledger's absence talking, not the chart being broken.
	if !strings.Contains(body, "<svg") {
		t.Fatal("the chart is missing even though the ledger answered")
	}
}

func TestAdminFiltersNameTheChoiceAndStayInTheURL(t *testing.T) {
	// Two segments both reading "all" was a bug worth a rule: the labels leaked the
	// query parameters instead of naming the operator's decision. Each group is
	// labelled, each chip is a real href, and the choice is in the URL so the view
	// is bookmarkable.
	panel, _, password := testUI(t)
	cookie := signIn(t, panel, password)

	req := httptest.NewRequest(http.MethodGet, "/admin/sites/example.com?range=30d&result=failures", nil)
	req.AddCookie(cookie)

	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)

	body := recorder.Body.String()
	for _, want := range []string{
		"Window", "Show",
		`?range=30d&amp;result=failures`, // the 30d chip keeps the failures choice
		`?range=30d`,                     // the failures chip keeps the window
		`?range=all`,                     // and "all" is a window, not an absence
		`aria-current="true"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("the filters never mention %q:\n%s", want, body)
		}
	}

	// Every chip is a link: no form, no button, nothing that needs a script.
	for _, match := range regexp.MustCompile(`<a class="chip"[^>]*>`).FindAllString(body, -1) {
		if !strings.Contains(match, "href=") {
			t.Fatalf("a filter chip is not a link: %s", match)
		}
	}

	// Without any query the default window is 7d and the default result is every
	// submission, and exactly one chip in each group says so. The rail's own entry
	// is a third current element and is not a chip, which is why this counts chips.
	plain := httptest.NewRequest(http.MethodGet, "/admin/sites/example.com", nil)
	plain.AddCookie(cookie)
	recorder = httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, plain)

	currentChip := regexp.MustCompile(`class="chip"[^>]*aria-current="true"`)
	if got := len(currentChip.FindAllString(recorder.Body.String(), -1)); got != 2 {
		t.Fatalf("%d chips are marked current on an unfiltered page, want one per group", got)
	}
}

func TestAdminRailIsOnEverySignedInPage(t *testing.T) {
	// The rail is the site switch, and a switch that disappears on some pages is not
	// one. It is absent on the login page only: a signed-out visitor is not owed the
	// list of hosts.
	panel, _, password := testUI(t)
	cookie := signIn(t, panel, password)

	// The unknown path is behind the same guard: its 404 renders in the shell, and the
	// shell carries the rail, which names every host this instance serves.
	for _, path := range []string{"/admin/sites", "/admin/sites/example.com", "/admin/sitez"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(cookie)
		recorder := httptest.NewRecorder()
		panel.routes().ServeHTTP(recorder, req)

		body := recorder.Body.String()
		if !strings.Contains(body, `class="rail"`) {
			t.Fatalf("%s has no rail", path)
		}
		// The dot is never colour alone: its label is the word a sighted reader
		// sees in the table. The word comes from keyStateWord, not from this test -
		// it was "checking" and is "unverified" now, and a literal here went red for
		// a vocabulary change that was correct.
		pending := `role="img" aria-label="` + keyStateWord(keyStatePending) + `"`
		if !strings.Contains(body, pending) {
			t.Fatalf("%s has no dot labelled %q:\n%s", path, keyStateWord(keyStatePending), body)
		}
	}

	// The current page is marked, and only it.
	req := httptest.NewRequest(http.MethodGet, "/admin/sites/example.com", nil)
	req.AddCookie(cookie)
	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)
	if got := strings.Count(recorder.Body.String(), `aria-current="true"`); got != 3 {
		// two filter chips plus the site's own rail entry
		t.Fatalf("%d elements are current on the site page, want the rail entry and both filter groups", got)
	}

	recorder = httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/admin/login", nil))
	if strings.Contains(recorder.Body.String(), `class="rail"`) {
		t.Fatal("the login page lists the signed-in site rail")
	}
}

// ---------------------------------------------------------------- the five fixes

// renderedSite returns a site's page as a signed-in reader gets it.
func renderedSite(t *testing.T, host string, setup func(*server, *ledger)) string {
	t.Helper()

	panel, srv, password := testUI(t)
	cookie := signIn(t, panel, password)
	setup(srv, srv.ledger)

	req := httptest.NewRequest(http.MethodGet, "/admin/sites/"+host, nil)
	req.AddCookie(cookie)

	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}

	return recorder.Body.String()
}

func TestAdminHistoryRowsShowThePathAndKeepTheURLInTheTitle(t *testing.T) {
	// Every row on a site's page shares one origin, so printing it fifty times says
	// nothing and pushes the part that does differ - the path - onto a second line.
	// The path is the cell, on one line; the full URL is the cell's title.
	body := renderedSite(t, "example.com", func(_ *server, opened *ledger) {
		opened.record("example.com", []string{"https://example.com/api/v2/reference/7?page=2"}, time.Now(), 200, "", "")
		opened.record("example.com", []string{"https://example.com"}, time.Now(), 200, "", "")
	})

	for _, want := range []string{
		// The path is the drawn text, hidden from assistive technology because the
		// full address beside it says everything the path does and more.
		`title="https://example.com/api/v2/reference/7?page=2"><span aria-hidden="true">/api/v2/reference/7?page=2</span>`,
		`title="https://example.com"><span aria-hidden="true">/</span>`,
		// And the full address is in the cell for a screen reader or a keyboard,
		// not only in a title attribute nobody without a mouse can reach.
		`<span class="sr-only">https://example.com/api/v2/reference/7?page=2</span>`,
		`<span class="sr-only">https://example.com</span>`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("the URL cell is missing %q:\n%s", want, body)
		}
	}

	// The origin is the page's heading; the table does not repeat it as visible text.
	if strings.Contains(body, `aria-hidden="true">https://example.com`) {
		t.Fatalf("the URL cell still draws the whole address:\n%s", body)
	}
}

func TestAdminAttentionEdgeCarriesTheRowsOwnVerdict(t *testing.T) {
	// The edge is the verdict, so it cannot be one colour for every row in the list:
	// a throttled row reads amber and a refused row reads red. The row class is what
	// the stylesheet paints, and it comes from the same function as the word.
	cases := map[string]struct {
		status int
		reason string
		want   string
	}{
		"accepted":              {status: 200, want: ""},
		"throttled":             {status: 429, reason: reasonRateLimited, want: "warn"},
		"engine unavailable":    {status: 503, want: "warn"},
		"refused":               {status: 403, reason: reasonKeyRejected, want: "bad"},
		"no answer":             {status: 0, reason: reasonEngineError, want: "bad"},
		"a status with no word": {status: 302, want: "bad"},
	}

	for name, testCase := range cases {
		if got := statusTone(testCase.status, testCase.reason); got != testCase.want {
			t.Fatalf("%s: statusTone(%d) = %q, want %q", name, testCase.status, got, testCase.want)
		}
	}

	body := renderedSite(t, "example.com", func(_ *server, opened *ledger) {
		opened.record("example.com", []string{"https://example.com/throttled"}, time.Now(), 429, reasonRateLimited, "")
		opened.record("example.com", []string{"https://example.com/refused"}, time.Now(), 403, reasonKeyRejected, "")
	})

	for _, want := range []string{`class="attention warn"`, `class="attention bad"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("no row carries %s:\n%s", want, body)
		}
	}
	if strings.Contains(body, `class="attention"`) {
		t.Fatal("a row is in the attention list with no verdict tone, so its edge paints nothing")
	}
}

func TestAdminAttentionSurvivesAFailedKeyAboveAnAcceptedRow(t *testing.T) {
	// A failed key raises the row even when the last submission was accepted. The
	// edge must then say what the key says - red - instead of falling back to the
	// accepted word's (absent) tone and painting nothing.
	panel, srv, password := testUI(t)
	srv.ledger.record("example.com", []string{"https://example.com/a"}, time.Now(), 200, "", "")
	srv.setKeyState("example.com", keyStateFailed, "key file rejected: key file returned 404")

	cookie := signIn(t, panel, password)
	req := httptest.NewRequest(http.MethodGet, "/admin/sites", nil)
	req.AddCookie(cookie)

	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)
	body := recorder.Body.String()

	if !strings.Contains(body, `class="attention bad"`) {
		t.Fatalf("a row with a failed key and an accepted last result has no red edge:\n%s", body)
	}
	if !strings.Contains(body, "accepted 200") {
		t.Fatalf("the last result was changed by the key state:\n%s", body)
	}
}

func TestAdminSitePageFoldsTheKeyClauseIntoTheChip(t *testing.T) {
	// "could not be fetched" on a line of its own read as an unrelated sentence. It
	// belongs to the word it explains, on the same line, and in the chip's title for
	// a window too narrow to show it.
	body := renderedSite(t, "example.com", func(srv *server, _ *ledger) {
		srv.setKeyState("example.com", keyStatePending, `key file unreachable: fetch key file: Get "https://example.com/key.txt": EOF`)
	})

	line := regexp.MustCompile(`(?s)<p class="title-line site-meta">(.*?)</p>`).FindStringSubmatch(body)
	if line == nil {
		t.Fatalf("the site header has no chip line:\n%s", body)
	}

	for _, want := range []string{
		keyStateWord(keyStatePending),
		"· could not be fetched",
		"covers ",
		`title="could not be fetched"`,
	} {
		if !strings.Contains(line[1], want) {
			t.Fatalf("the chip line never mentions %q:\n%s", want, line[1])
		}
	}

	// And the clause is not a paragraph of its own any more.
	if strings.Contains(line[1], `class="clause"`) {
		t.Fatalf("the key clause is still on its own line:\n%s", line[1])
	}
}

// ---------------------------------------------------------------- the eleven fixes

// readoutValues pulls the readout label → value pairs out of a rendered page.
func readoutValues(t *testing.T, body string) map[string]string {
	t.Helper()

	cell := regexp.MustCompile(`(?s)<span class="eyebrow">([^<]+)</span>\s*<span class="readout-value[^"]*">([^<]*)</span>`)
	values := make(map[string]string)
	for _, match := range cell.FindAllStringSubmatch(body, -1) {
		values[strings.TrimSpace(match[1])] = strings.TrimSpace(match[2])
	}
	if len(values) == 0 {
		t.Fatalf("the page has no readouts:\n%s", body)
	}

	return values
}

// cssRule returns one selector's declaration block, so a test can say what a rule
// must contain instead of finding a phrase somewhere in the file.
func cssRule(t *testing.T, source, selector string) string {
	t.Helper()

	at := strings.Index(source, selector+" {")
	if at < 0 {
		t.Fatalf("app.css has no rule for %q", selector)
	}
	end := strings.Index(source[at:], "}")
	if end < 0 {
		t.Fatalf("app.css has an unterminated rule for %q", selector)
	}

	return source[at : at+end]
}

func TestAdminEmptyStateNamesTheWindowItIsEmptyOf(t *testing.T) {
	// The 7d and 30d views said "Nothing submitted yet", which is a claim about all
	// time: a forty-day-old submission was one click away at range=all. Only "all"
	// means ever.
	old := time.Now().AddDate(0, 0, -40)

	body := renderedSite(t, "example.com", func(_ *server, opened *ledger) {
		opened.record("example.com", []string{"https://example.com/ancient"}, old, 200, "", "")
	})

	if !strings.Contains(body, "Nothing sent in this window") {
		t.Fatalf("the 7d view does not say which window it is empty of:\n%s", body)
	}
	if strings.Contains(body, "Nothing submitted yet") {
		t.Fatal("the 7d view claims the host has never submitted anything")
	}

	// A host that has never sent anything is where "ever" is the true word, and it is
	// only true at range=all.
	panel, _, password := testUI(t)
	cookie := signIn(t, panel, password)

	for _, testCase := range []struct {
		query string
		want  string
	}{
		{query: "", want: "Nothing sent in this window"},
		{query: "?range=all", want: "Nothing submitted yet"},
		{query: "?range=all&q=nothing-matches-this", want: "No submissions match this filter"},
		{query: "?result=failures", want: "No submissions match this filter"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/admin/sites/example.com"+testCase.query, nil)
		req.AddCookie(cookie)
		recorder := httptest.NewRecorder()
		panel.routes().ServeHTTP(recorder, req)

		if !strings.Contains(recorder.Body.String(), testCase.want) {
			t.Fatalf("%s does not say %q:\n%s", testCase.query, testCase.want, recorder.Body.String())
		}
	}
}

func TestAdminALongHostIsContainedInItsColumns(t *testing.T) {
	// A 61-character punycode label is legal and is the one string on the page the
	// instance does not control. It must break or ellipsise in every box that prints
	// it instead of widening the pane or painting over the next column.
	const long = "this-is-a-very-long-punycode-label-with-no-hyphens-at-all-12345678.example"

	css, err := os.ReadFile("static/app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}

	if rule := cssRule(t, string(css), "h1"); !strings.Contains(rule, "overflow-wrap: anywhere") {
		t.Fatalf("h1 does not break a host with nowhere to break:\n%s", rule)
	}
	if rule := cssRule(t, string(css), "table.data .host"); !strings.Contains(rule, "text-overflow: ellipsis") {
		t.Fatalf("the host column does not ellipsise:\n%s", rule)
	}
	if rule := cssRule(t, string(css), ".rail-item .rail-host"); !strings.Contains(rule, "min-width: 0") {
		t.Fatalf("the rail's host cannot shrink, so its ellipsis never happens:\n%s", rule)
	}
	// On narrow the row is a block, so wrapping is preferred to clipping.
	if !strings.Contains(string(css), "table.data .host,\n  table.data .host a {") {
		t.Fatal("the narrow layout does not let a long host wrap")
	}

	// And the page renders it rather than dropping it.
	panel, srv, password := testUI(t)
	rt := srv.rt.Load()
	cfg := *rt.cfg
	cfg.Sites = []Site{{Host: long, IndexNowKey: strings.Repeat("k", 32), Token: testToken}}
	srv.rt.Store(newRuntime(&cfg, rt.client))
	cookie := signIn(t, panel, password)

	req := httptest.NewRequest(http.MethodGet, "/admin/sites", nil)
	req.AddCookie(cookie)
	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)

	if got := strings.Count(recorder.Body.String(), long); got < 2 {
		t.Fatalf("the long host appears %d times, want it in both the rail and the table", got)
	}
}

func TestAdminCountsTheSameDaysItDraws(t *testing.T) {
	// The table used to count a rolling 30 x 24h while the readout counted 30
	// calendar days, so a page could say "Sent 30d 3" above four rows. Both now start
	// at the midnight that begins the earliest counted day, and one function decides
	// that midnight.
	now := time.Date(2026, 12, 2, 15, 30, 0, 0, time.UTC)

	if since, _ := rangeParam("30d", now); !since.Equal(chartSince(now)) {
		t.Fatalf("the 30d window starts at %v, the chart at %v", since, chartSince(now))
	}
	if since, _ := rangeParam("7d", now); !since.Equal(windowStart(summaryDays, now)) {
		t.Fatalf("the 7d window starts at %v, want the day the rail counts from", since)
	}
	// 24h is the one rolling window, and it is labelled in hours.
	if since, _ := rangeParam("24h", now); !since.Equal(now.Add(-24 * time.Hour)) {
		t.Fatalf("24h starts at %v, want a rolling day", since)
	}
	// The alignment is a midnight, not an instant.
	if since, _ := rangeParam("30d", now); since.Hour() != 0 || since.Minute() != 0 || since.Second() != 0 {
		t.Fatalf("the 30d window starts at %v, which is not a day boundary", since)
	}

	// And the page proves it: four rows in the thirty days, four in the readout.
	at := now.AddDate(0, 0, -10)
	body := renderedSiteQuery(t, "?range=30d", func(_ *server, opened *ledger) {
		opened.record("example.com", []string{"https://example.com/1", "https://example.com/2"}, at, 200, "", "")
		opened.record("example.com", []string{"https://example.com/3"}, at, 403, reasonKeyRejected, "")
		opened.record("example.com", []string{"https://example.com/4"}, time.Now(), 200, "", "")
	})

	if values := readoutValues(t, body); values["Sent 30d"] != "4" {
		t.Fatalf("Sent 30d reads %q, want the four rows the table shows", values["Sent 30d"])
	}
	if got := strings.Count(body, `<td class="url"`); got != 4 {
		t.Fatalf("the 30d table shows %d rows, want 4", got)
	}
}

// renderedSiteQuery is renderedSite with a query string, for the window tests.
func renderedSiteQuery(t *testing.T, query string, setup func(*server, *ledger)) string {
	t.Helper()

	panel, srv, password := testUI(t)
	cookie := signIn(t, panel, password)
	setup(srv, srv.ledger)

	req := httptest.NewRequest(http.MethodGet, "/admin/sites/example.com"+query, nil)
	req.AddCookie(cookie)

	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}

	return recorder.Body.String()
}

func TestAdminFleetCountsOnlyTheSitesOnThePage(t *testing.T) {
	// A host removed from config.yaml keeps its rows in the ledger. Counting them
	// would put a number on the page that no site page can account for, so the fleet
	// readout and chart are the sum of the hosts the operator can actually open.
	body := renderedSites(t, func(opened *ledger) {
		opened.record("example.com", []string{"https://example.com/a"}, time.Now(), 200, "", "")
		opened.record("gone.example", []string{"https://gone.example/a"}, time.Now(), 200, "", "")
	})

	values := readoutValues(t, body)
	if values["Sent 30d"] != "1" {
		t.Fatalf("Sent 30d reads %q, want the one row belonging to a configured site", values["Sent 30d"])
	}
	if values["Sites"] != "1" {
		t.Fatalf("Sites reads %q, want 1", values["Sites"])
	}
}

func TestAdminPrintsNoAttentionNumberItCannotJustify(t *testing.T) {
	// Needs attention is built from the key state and the last submission. Without a
	// ledger the second half is missing, so the number would be silently incomplete -
	// and the prose in the title would repeat it. Both go; the rows' edges and the
	// Key column still say what is known.
	panel, srv, password := testUI(t)
	cookie := signIn(t, panel, password)
	srv.setKeyState("example.com", keyStateFailed, "key file rejected: key file returned 404")
	srv.ledger = nil

	req := httptest.NewRequest(http.MethodGet, "/admin/sites", nil)
	req.AddCookie(cookie)
	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)
	body := recorder.Body.String()

	if got := readoutValues(t, body)["Needs attention"]; got != noValue {
		t.Fatalf("Needs attention reads %q without a ledger, want %q", got, noValue)
	}
	// The phrase may only appear when the ledger was readable; the substring test is
	// on the whole clause, because "needs attention" is a substring of the calm
	// phrase and testing for it alone would make this assertion fire on nothing.
	if strings.Contains(body, " configured · ") {
		t.Fatalf("the title still states a health clause it cannot justify:\n%s", body)
	}
	// What is known is still carried by the row.
	if !strings.Contains(body, `class="attention bad"`) {
		t.Fatalf("the failed key lost its edge when the ledger went:\n%s", body)
	}
}

func TestAdminUnknownPathAnswersInTheShell(t *testing.T) {
	// "/admin/sitez" used to be a bare "404 page not found" in plain text. A typo
	// under the panel's own prefix belongs in the panel.
	panel, _, password := testUI(t)
	cookie := signIn(t, panel, password)

	req := httptest.NewRequest(http.MethodGet, "/admin/sitez", nil)
	req.AddCookie(cookie)
	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)

	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", recorder.Code)
	}

	body := recorder.Body.String()
	for _, want := range []string{`class="rail"`, "Page not found", `href="/admin/sites"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("the unknown path does not answer in the shell (%q missing):\n%s", want, body)
		}
	}
	if strings.Contains(body, "404 page not found") {
		t.Fatalf("the unknown path is still the plain-text 404:\n%s", body)
	}

	// And a signed-out visitor is not shown the rail, which names every host.
	recorder = httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/admin/sitez", nil))
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("status = %d without a session, want a redirect to the form", recorder.Code)
	}
}

func TestAdminStatusWordAgreesWithTheCounts(t *testing.T) {
	// The counts are built on one test - a row is accepted when its reason is empty -
	// so the word has to be too. A 301 that carried a reason used to read "no answer"
	// over the clause "engine refused it" while the readout counted it refused.
	cases := map[string]struct {
		status int
		reason string
		want   string
	}{
		"a redirect that carried a reason":       {status: http.StatusMovedPermanently, reason: reasonEngineRejected, want: "refused"},
		"a redirect with nothing recorded":       {status: http.StatusMovedPermanently, reason: "", want: "no answer"},
		"a 2xx that is not 200 or 202, reasoned": {status: http.StatusNoContent, reason: reasonEngineRejected, want: "refused"},
		"nothing came back at all":               {status: 0, reason: reasonEngineError, want: "no answer"},
		"throttled is still throttled":           {status: http.StatusTooManyRequests, reason: reasonRateLimited, want: "throttled"},
		"accepted":                               {status: http.StatusAccepted, reason: reasonAccepted, want: "accepted"},
	}

	for name, testCase := range cases {
		if got := statusWord(testCase.status, testCase.reason); got != testCase.want {
			t.Fatalf("%s: statusWord(%d, %q) = %q, want %q", name, testCase.status, testCase.reason, got, testCase.want)
		}

		// The same rule decides the tone, so the word and the edge cannot disagree.
		wantTone := map[string]string{"accepted": "", "throttled": "warn"}[testCase.want]
		if _, known := map[string]string{"accepted": "", "throttled": "warn"}[testCase.want]; !known {
			wantTone = "bad"
		}
		if got := statusTone(testCase.status, testCase.reason); got != wantTone {
			t.Fatalf("%s: statusTone(%d, %q) = %q, want %q", name, testCase.status, testCase.reason, got, wantTone)
		}
	}
}

func TestAdminChartStatesEachDayOnceAndNamesTheRailWindow(t *testing.T) {
	// One <title> per day: a day with two segments used to be announced twice. And
	// the rail's counts now say their window once, where it is visible, instead of in
	// a tooltip per number.
	body := renderedSites(t, func(opened *ledger) {
		opened.record("example.com", []string{"https://example.com/a"}, time.Now(), 200, "", "")
		opened.record("example.com", []string{"https://example.com/b"}, time.Now(), 403, reasonKeyRejected, "")
	})

	if got := strings.Count(body, "<g class=\"day\">"); got != chartDays {
		t.Fatalf("%d day groups, want %d", got, chartDays)
	}
	// Inside the chart only: the document has a <title> of its own in <head>.
	svg := body[strings.Index(body, "<svg"):]
	svg = svg[:strings.Index(svg, "</svg>")]
	if got := strings.Count(svg, "<title>"); got != chartDays {
		t.Fatalf("%d chart titles for %d days, want one per day", got, chartDays)
	}
	if !strings.Contains(body, "<p class=\"rail-eyebrow\">Sites · 7d</p>") {
		t.Fatalf("the rail does not name the window of its counts:\n%s", body)
	}
	if strings.Contains(body, "sent in 7 days") {
		t.Fatal("the rail still keeps its window in a tooltip")
	}
}

func TestAdminReadoutValuesAreOneShortForm(t *testing.T) {
	// LAST SUCCESS used to fall back to a date at display size: the only timestamp in
	// the panel in a different form from the rest, and wide enough at 26px to wrap
	// inside a half-width cell at 390px. It now prints the same form the tables do,
	// with the absolute in the readout's title - and no readout value is long enough
	// to wrap the strip.
	// The window is "all" so the same row is on the page as a table row too, which is
	// what makes the one-form claim testable.
	at := time.Now().AddDate(0, 0, -22)

	body := renderedSiteQuery(t, "?range=all", func(_ *server, opened *ledger) {
		opened.record("example.com", []string{"https://example.com/a"}, at, 200, "", "")
	})

	want := ageForHumans(at, time.Now())
	if want != "3w ago" {
		t.Fatalf("a three-week-old submission reads %q, want a short relative form", want)
	}
	if !strings.Contains(body, `title="`+at.UTC().Format(time.RFC3339)+`">`+want+`</span>`) {
		t.Fatalf("LAST SUCCESS does not print %q with the absolute in the title:\n%s", want, body)
	}

	// The table's When cell for the same row prints the same form: one fact, one
	// format, on two screens.
	if !strings.Contains(body, ">"+want+"</time>") {
		t.Fatalf("the When cell does not use the readout's form (%q):\n%s", want, body)
	}

	// No readout holds a date or anything long enough to wrap at 390px. Eight
	// characters of mono at 26px is about 125px in a cell that is 158px wide there.
	for label, value := range readoutValues(t, body) {
		if strings.Contains(value, "-") || len([]rune(value)) > 8 {
			t.Fatalf("the %q readout prints %q, which is a date or too wide for the strip", label, value)
		}
	}

	// The guard itself, so a value nobody has thought of yet cannot break the strip.
	css, err := os.ReadFile("static/app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	if rule := cssRule(t, string(css), ".readout-value"); !strings.Contains(rule, "white-space: nowrap") {
		t.Fatalf("a readout value may still wrap mid-value:\n%s", rule)
	}
}

func TestAdminLastSuccessSaysNeverOrNothingWhenItMust(t *testing.T) {
	// Two absences, two words, and neither is a date: a host that has never been
	// accepted says "never", and an unreadable ledger says "—" with no title.
	empty := renderedSite(t, "example.com", func(_ *server, _ *ledger) {})
	if got := readoutValues(t, empty)["Last success"]; got != "never" {
		t.Fatalf("a host with nothing accepted reads %q, want never", got)
	}

	panel, srv, password := testUI(t)
	cookie := signIn(t, panel, password)
	srv.ledger = nil

	req := httptest.NewRequest(http.MethodGet, "/admin/sites/example.com", nil)
	req.AddCookie(cookie)
	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)

	body := recorder.Body.String()
	if got := readoutValues(t, body)["Last success"]; got != noValue {
		t.Fatalf("Last success reads %q without a ledger, want %q", got, noValue)
	}
	if strings.Contains(body, `class="readout-value" title=`) || strings.Contains(body, `class="readout-value" title`) {
		t.Fatalf("an unknown last success carries a title it cannot back up:\n%s", body)
	}
}

// ---------------------------------------------------------------- two promises

// inlineHandlerAttr finds an inline event handler inside a tag. The search is
// anchored on a tag's opening so that a word like "on it=" in prose cannot look
// like an attribute.
var inlineHandlerAttr = regexp.MustCompile(`(?i)<[a-z][a-z0-9]*[^<>]*\son[a-z]+\s*=`)

// stripTemplateComments removes {{/* ... */}} blocks, so a template may quote the
// tag this file forbids without the quote reading as the tag.
func stripTemplateComments(source string) string {
	var out strings.Builder

	for {
		at := strings.Index(source, "{{/*")
		if at < 0 {
			out.WriteString(source)
			return out.String()
		}

		out.WriteString(source[:at])

		end := strings.Index(source[at:], "*/}}")
		if end < 0 {
			// An unterminated comment is a template that will not parse, and the
			// panel refuses to start rather than serving half a page.
			return out.String()
		}

		source = source[at+end+len("*/}}"):]
	}
}

func TestAdminPagesNeedNoScript(t *testing.T) {
	// The panel is opened when something else is broken, which is the worst possible
	// moment to depend on a script that may not have loaded: a page that needs one
	// fails as a blank screen at exactly the point where the operator has nothing else
	// to look at. So no page may carry a <script> tag or an inline event handler, and
	// the strict CSP that drops both is only affordable because of it.
	//
	// The check reads the embedded templates rather than a rendered page. Every page is
	// rendered from these and nothing else, so a template with neither is a panel with
	// neither - and a scan of one page would miss the four that were not scanned.
	// Comments are stripped first: the templates' own prose says in words that there is
	// no script tag, and a scanner that could not tell a comment from markup would fail
	// on the sentence that states the rule.
	names, err := fs.Glob(templateFS, "templates/*.html")
	if err != nil {
		t.Fatalf("list the embedded templates: %v", err)
	}
	if len(names) == 0 {
		t.Fatal("no templates are embedded, so the panel has nothing to render")
	}

	for _, name := range names {
		raw, err := templateFS.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}

		source := stripTemplateComments(string(raw))

		if at := strings.Index(strings.ToLower(source), "<script"); at >= 0 {
			end := at + 160
			if end > len(source) {
				end = len(source)
			}

			t.Fatalf("%s carries a script tag, and the panel has to work without one:\n%s",
				name, source[at:end])
		}

		if tag := inlineHandlerAttr.FindString(source); tag != "" {
			// With default-src 'none' the browser drops the handler silently, which
			// leaves a control that looks alive and does nothing - a worse failure than
			// an honest one, and the reason the policy can be this strict.
			t.Fatalf("%s carries an inline event handler (%s); the CSP forbids it and no page needs it",
				name, strings.TrimSpace(tag))
		}
	}
}

func TestAdminStatusWordAgreesWithTheReason(t *testing.T) {
	// One row's verdict is decided in three places, and they have to agree: statusWord
	// picks the word, statusTone takes the colour from that word, and the ledger's
	// counts decide whether the row is a refusal at all - a row is refused when its
	// reason is not empty. The 301 case is what disagreement looked like: a row the
	// readout counted refused printed NO ANSWER 301 with "engine refused it" under it.
	//
	// The promise is that the reason decides acceptance, because it is the ledger's
	// record of what the engine said, and the status only decides which of the
	// non-accepted words the row gets. The first table walks the vocabulary at the
	// status each reason is actually recorded with. The second walks every status the
	// ledger can hold against every reason, because the columns are unconstrained: a
	// hand-edited row or an older schema can pair any two, and the panel's job is not
	// to lie about the rows it did not write.
	recorded := []struct {
		status int
		reason string
		word   string
		tone   string
	}{
		// What the writer records when the engine accepted the batch.
		{http.StatusOK, reasonAccepted, "accepted", ""},
		{http.StatusAccepted, reasonAccepted, "accepted", ""},

		// What it records when the engine answered and refused.
		{http.StatusBadRequest, reasonBadRequest, "refused", "bad"},
		{http.StatusForbidden, reasonKeyRejected, "refused", "bad"},
		{http.StatusUnprocessableEntity, reasonHostMismatch, "refused", "bad"},
		{http.StatusTooManyRequests, reasonRateLimited, "throttled", "warn"},
		// A redirect that the client surfaced rather than followed, and a 5xx: both
		// carry a reason, so both are refusals whatever the code says.
		{http.StatusMovedPermanently, reasonEngineRejected, "refused", "bad"},
		{http.StatusInternalServerError, reasonEngineError, "refused", "bad"},

		// The engine was never asked: no status to print, and the word says so rather
		// than inventing the 0.
		{0, reasonInvalidURL, "no answer", "bad"},
		{0, reasonOutOfKeyScope, "no answer", "bad"},
		{0, reasonTooMany, "no answer", "bad"},
		{0, reasonNonDefaultPort, "no answer", "bad"},
		{0, reasonPayloadTooLarge, "no answer", "bad"},
		{0, reasonUnknownToken, "no answer", "bad"},
		{0, reasonMethodNotAllowed, "no answer", "bad"},
		{0, reasonThrottled, "no answer", "bad"},
		{0, reasonOverloaded, "no answer", "bad"},
		{0, reasonNoLedger, "no answer", "bad"},
		// An engine error that never landed is a reason with no status: the request
		// left, and nothing came back.
		{0, reasonEngineError, "no answer", "bad"},
	}

	for _, testCase := range recorded {
		if got := statusWord(testCase.status, testCase.reason); got != testCase.word {
			t.Fatalf("statusWord(%d, %q) = %q, want %q", testCase.status, testCase.reason, got, testCase.word)
		}
		if got := statusTone(testCase.status, testCase.reason); got != testCase.tone {
			t.Fatalf("statusTone(%d, %q) = %q, want %q: the edge and the word must be the same verdict",
				testCase.status, testCase.reason, got, testCase.tone)
		}
		// The label is what the row prints, so the promise is about the label and not
		// only about statusWord: "accepted 200" and "refused 403" are one string.
		if testCase.reason != "" {
			if label := resultLabel(testCase.status, testCase.reason); strings.Contains(label, "accepted") {
				t.Fatalf("a row with status %d and reason %q is counted refused but prints %q",
					testCase.status, testCase.reason, label)
			}
		}
	}

	// Every status the ledger can hold, against every reason it can hold. None of the
	// pairs may print "accepted": the counts are built from the reason, so a word
	// saying otherwise is a contradiction inside one row.
	statuses := []int{
		0,
		http.StatusOK, http.StatusAccepted, http.StatusNoContent, http.StatusPartialContent,
		http.StatusMovedPermanently, http.StatusNotModified,
		http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden,
		http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusUnprocessableEntity,
		http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable,
	}
	reasons := []string{
		reasonBadRequest, reasonInvalidURL, reasonTooMany, reasonNonDefaultPort,
		reasonKeyRejected, reasonHostMismatch, reasonOutOfKeyScope, reasonRateLimited,
		reasonEngineRejected, reasonEngineError, reasonPayloadTooLarge, reasonUnknownToken,
		reasonNoLedger, reasonMethodNotAllowed, reasonThrottled, reasonOverloaded,
		// A reason this build has never heard of is still a refusal: the writer's
		// vocabulary can grow a member before the panel's does.
		"a_reason_this_build_does_not_know",
	}

	for _, status := range statuses {
		for _, reason := range reasons {
			if got := statusWord(status, reason); got == "accepted" {
				t.Fatalf("status %d with reason %q is counted refused by the readouts but prints %q: "+
					"the reason has to decide acceptance before the status decides the word",
					status, reason, got)
			}
		}
	}

	// And the same fact where an operator meets it. One 301 row is recorded, the
	// overview is rendered, and the refused count above the table and the word inside
	// it have to say the same thing - this is the regression, not a unit of it.
	body := renderedSites(t, func(opened *ledger) {
		opened.record("example.com", []string{"https://example.com/redirected"},
			time.Now(), http.StatusMovedPermanently, reasonEngineRejected, "203.0.113.7")
	})

	if got := readoutValues(t, body)["Refused 30d"]; got != "1" {
		t.Fatalf("the readout counts %q refusals, want 1: a non-empty reason is a refusal", got)
	}

	cell := regexp.MustCompile(`class="status[^"]*">([^<]*)<`)
	match := cell.FindStringSubmatch(body)
	if match == nil {
		t.Fatalf("the site row has no verdict word:\n%s", body)
	}
	if strings.Contains(match[1], "accepted") {
		t.Fatalf("the row prints %q while the readout above it counts it refused", match[1])
	}
	if want := "refused " + strconv.Itoa(http.StatusMovedPermanently); match[1] != want {
		t.Fatalf("the row prints %q, want %q: the word and the code", match[1], want)
	}
}
