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

	for _, path := range []string{"/admin/sites", "/admin/sites/example.com"} {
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

func TestAdminAnswersAnHTMXRequestWithARedirectHeader(t *testing.T) {
	// Swapping a whole login page into a table is not what the click asked for, so
	// an htmx request is told to navigate instead of being handed HTML.
	panel, _, _ := testUI(t)

	req := httptest.NewRequest(http.MethodGet, "/admin/sites", nil)
	req.Header.Set("HX-Request", "true")

	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, req)

	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", recorder.Code)
	}
	if got := recorder.Header().Get("HX-Redirect"); got != "/admin/login" {
		t.Fatalf("HX-Redirect = %q, want /admin/login", got)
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
	for _, want := range []string{"example.com", "/admin/sites/example.com", "200"} {
		if !strings.Contains(body, want) {
			t.Fatalf("the page never mentions %q:\n%s", want, body)
		}
	}

	// The token must appear masked and never in full: the page is a place someone
	// may screen-share.
	if strings.Contains(body, testToken) {
		t.Fatal("the full site token is on the page")
	}
	if !strings.Contains(body, maskedToken(testToken)) {
		t.Fatal("the masked token is missing from the page")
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
	if !strings.Contains(recorder.Body.String(), "ledger is not available") {
		t.Fatalf("the page does not say the ledger is missing:\n%s", recorder.Body.String())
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
	for _, want := range []string{"script-src 'self'", "frame-ancestors 'none'", "object-src 'none'", "base-uri 'none'"} {
		if !strings.Contains(policy, want) {
			t.Fatalf("CSP is missing %q: %s", want, policy)
		}
	}
	// The whole reason the panel can keep this policy.
	if strings.Contains(policy, "unsafe-eval") {
		t.Fatalf("CSP allows unsafe-eval: %s", policy)
	}
}

func TestAdminTemplatesAvoidEveryEvalFeature(t *testing.T) {
	// htmx compiles three things to JavaScript at runtime, and all three need
	// unsafe-eval. This is the guard that keeps a future edit from quietly
	// requiring it: the panel would keep working, and the CSP would have to be
	// weakened to match.
	files, err := templateFS.ReadDir("templates")
	if err != nil {
		t.Fatalf("read templates: %v", err)
	}

	forbidden := []*regexp.Regexp{
		regexp.MustCompile(`hx-on[:=]`),           // hx-on:click="..." and friends
		regexp.MustCompile(`hx-trigger="[^"]*\[`), // trigger filters: hx-trigger="x[cond]"
		regexp.MustCompile(`\bjs:`),               // hx-vals/hx-headers js: prefix
	}

	for _, entry := range files {
		name := "templates/" + entry.Name()
		body, err := templateFS.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}

		// Template comments are stripped of nothing, so the scan skips lines that
		// are only a comment: the rationale above names these features on purpose.
		for i, line := range strings.Split(string(body), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") ||
				strings.HasPrefix(strings.TrimSpace(line), "templates uses") {
				continue
			}

			for _, pattern := range forbidden {
				if pattern.MatchString(line) {
					t.Fatalf("%s:%d uses a feature that needs unsafe-eval: %s", name, i+1, strings.TrimSpace(line))
				}
			}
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
	// The palette in docs/UI.md claims measured ratios. This is what makes that
	// claim stay true: every informational colour is checked against both the
	// panel and the canvas, and a later "nicer" hex is a red build.
	for _, theme := range []struct {
		name string
		dark bool
	}{{"light", false}, {"dark", true}} {
		t.Run(theme.name, func(t *testing.T) {
			tokens := appPalette(t, theme.dark)

			// Text a reader must read at 12 to 14px: 4.5:1 minimum.
			for _, name := range []string{"--ink", "--body", "--mute", "--link", "--error", "--warning"} {
				value, known := tokens[name]
				if !known {
					t.Fatalf("%s is missing from the %s theme", name, theme.name)
				}

				for _, surface := range []string{"--panel", "--canvas"} {
					if got := contrastRatio(value, tokens[surface]); got < 4.5 {
						t.Fatalf("%s on %s is %.2f:1 in %s, want at least 4.5", name, surface, got, theme.name)
					}
				}
			}

			// --hairline is decoration and is allowed to be faint; it must never
			// be the only thing that bounds a control, and --control-line is the
			// token that does that.
			if _, known := tokens["--hairline"]; !known {
				t.Fatalf("--hairline is missing from the %s theme", theme.name)
			}
			if _, known := tokens["--control-line"]; !known {
				t.Fatalf("--control-line is missing from the %s theme", theme.name)
			}
		})
	}
}

func TestAdminHTMXHasANoScriptFallback(t *testing.T) {
	// Every htmx attribute must sit on an element that still works without it.
	// The panel is opened when something is broken, so "the script did not load"
	// is not an acceptable way for it to fail.
	files, err := templateFS.ReadDir("templates")
	if err != nil {
		t.Fatalf("read templates: %v", err)
	}

	element := regexp.MustCompile(`(?s)<(form|a|button)\b[^>]*>`)

	for _, entry := range files {
		name := "templates/" + entry.Name()
		body, err := templateFS.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}

		for _, tag := range element.FindAllString(string(body), -1) {
			if !strings.Contains(tag, "hx-") {
				continue
			}
			if !strings.Contains(tag, "action=") && !strings.Contains(tag, "href=") {
				t.Fatalf("%s: %s has an htmx attribute and no action/href fallback", name, tag)
			}
		}
	}
}

func TestAdminHumanisesEngineDetail(t *testing.T) {
	// The panel used to print the engine's JSON into a table cell. What matters is
	// that a refusal becomes a clause, and that the raw body is still reachable
	// rather than thrown away.
	cases := map[string]struct {
		result submissionResult
		want   string
	}{
		"accepted": {
			result: submissionResult{EngineStatus: 200},
			want:   "",
		},
		"pending verification": {
			result: submissionResult{EngineStatus: 202},
			want:   "awaiting key check",
		},
		"key refused": {
			result: submissionResult{EngineStatus: 403, Reason: reasonKeyRejected,
				Detail: `{"errorCode":"UserForbiddedToAccessSite","message":"User is unauthorized to access the site."}`},
			want: "key file refused: User is unauthorized to access the site",
		},
		"throttled by the engine": {
			result: submissionResult{EngineStatus: 429, Reason: reasonRateLimited},
			want:   "engine is throttling this ip",
		},
		"never landed": {
			result: submissionResult{Reason: reasonEngineError, Detail: "dial tcp: connection refused"},
			want:   "engine did not answer: dial tcp: connection refused",
		},
		"unmapped reason is named": {
			result: submissionResult{EngineStatus: 418, Reason: "teapot"},
			want:   "unmapped reason: teapot",
		},
	}

	for name, testCase := range cases {
		got := engineDetailHuman(testCase.result)
		if got != testCase.want {
			t.Fatalf("%s: got %q, want %q", name, got, testCase.want)
		}
		if strings.Contains(got, "{") {
			t.Fatalf("%s: the clause still contains JSON: %q", name, got)
		}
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
		{at: now.Add(-40 * 24 * time.Hour), want: "2026-10-21"},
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
	// The footer is part of the shell, so it has to be populated by every page -
	// including the login page, which is the one a signed-out reader sees. It once
	// said "0 sites" and an empty endpoint there, because the page was rendered
	// with an empty struct.
	panel, _, password := testUI(t)

	recorder := httptest.NewRecorder()
	panel.routes().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/admin/login", nil))

	body := recorder.Body.String()
	if !strings.Contains(body, "1 site") && !strings.Contains(body, "1 sites") {
		t.Fatalf("the login page footer does not report the site count:\n%s", body)
	}
	if !strings.Contains(body, "api.indexnow.org") {
		t.Fatalf("the login page footer does not name the endpoint:\n%s", body)
	}

	// And the signed-in pages, which is where the same data comes from.
	cookie := signIn(t, panel, password)
	req := httptest.NewRequest(http.MethodGet, "/admin/sites", nil)
	req.AddCookie(cookie)

	signedIn := httptest.NewRecorder()
	panel.routes().ServeHTTP(signedIn, req)

	if !strings.Contains(signedIn.Body.String(), "api.indexnow.org") {
		t.Fatal("the sites page footer does not name the endpoint")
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
