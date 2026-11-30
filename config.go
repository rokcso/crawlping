package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	pathpkg "path"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Site is one origin this instance may submit for. The token is what
// authorizes a caller to submit on the site's behalf; the host is never taken
// from the request, so a leaked token cannot be used against another domain.
type Site struct {
	Host        string `yaml:"host"`
	IndexNowKey string `yaml:"indexnow_key"`
	KeyLocation string `yaml:"key_location"`
	// PathScope is derived from KeyLocation in loadConfig and cannot be set in
	// the file, so the two can never disagree. The IndexNow spec scopes the
	// URLs a key may submit to the directory its key file is served from, and
	// this is that directory: /catalog/key.txt -> /catalog/, /key.txt -> /.
	PathScope string `yaml:"-"`
	Token     string `yaml:"token"`
}

// Config is the mounted file. There is no environment layer: one file, read
// once at startup, 0600 on disk.
type Config struct {
	Listen           string `yaml:"listen"`
	IndexNowEndpoint string `yaml:"indexnow_endpoint"`
	Limits           Limits `yaml:"limits"`
	// DBPath turns the submission ledger on. Empty is off, and off is the
	// default: the ledger needs a directory this process can write to, and a
	// default path inside a container is a read-only filesystem and a startup
	// warning nobody reads. Configuring it is a deliberate act.
	DBPath string `yaml:"db_path"`
	// HistoryDays is how long a recorded submission is kept. It only applies when
	// DBPath is set.
	HistoryDays int `yaml:"history_days"`
	// AdminListen turns the web UI on and decides where it answers. Empty is off,
	// and off is the default.
	//
	// It is a second listener rather than a path on the first one on purpose: the
	// port Workers call must never serve HTML, and separating them by network is
	// stronger than separating them by an if statement. The UI also mutates
	// nothing yet, but it is the surface that will, so the split is made before it
	// has to be.
	AdminListen string `yaml:"admin_listen"`
	Sites       []Site `yaml:"sites"`
}

// Limits bounds one submission. They are global rather than per site: a batch is
// a property of the request, not of the origin it is for.
//
// The two are coupled, because a body has to be able to carry the URLs the count
// allows. Raising the count alone is the obvious mistake - the body cap would
// answer 413 on the first full batch - so the pair is checked together at
// startup instead of one of them failing later, per request.
type Limits struct {
	MaxURLs      int `yaml:"max_urls_per_request"`
	MaxBodyBytes int `yaml:"max_body_bytes"`
}

const (
	defaultListen   = "127.0.0.1:8080"
	defaultEndpoint = "https://api.indexnow.org/indexnow"

	// defaultHistoryDays is how long a recorded submission is kept when db_path
	// is set and history_days is not. Long enough to answer "what did I submit
	// last quarter" and short enough that the file does not grow without a
	// bound on a deployment that submits every day.
	defaultHistoryDays = 90
	// maxHistoryDays bounds the retention an operator may ask for, so a typo
	// cannot turn the ledger into something that never expires.
	maxHistoryDays = 3650

	// The submission limits. The defaults are deliberately far below what
	// IndexNow accepts: a code path that sends hundreds of URLs is usually
	// looping, and a small default makes that visible instead of expensive. The
	// ceiling is the protocol's own, so a site migration can be pointed at it.
	defaultMaxURLs      = 100
	defaultMaxBodyBytes = 64 << 10
	// specMaxURLsPerRequest is the per-request ceiling IndexNow documents.
	specMaxURLsPerRequest = 10000
	// maxBodyBytesCeiling bounds what one body may claim. Up to
	// maxInFlightEngineCalls bodies are held at once, so this is also the
	// worst-case memory a caller can make this process hold.
	maxBodyBytesCeiling = 8 << 20
	// minJSONBytesPerURL is the smallest one urlList entry can be: two quote
	// marks and the separating comma, before any characters of the URL itself.
	// A body cap below maxURLs*this can never carry a full batch, whatever the
	// URLs are, which is the mistake this catches.
	minJSONBytesPerURL = 16
	// planningBytesPerURL is what to size a body for in practice: a realistic
	// URL plus its quotes, comma and the surrounding JSON. It only appears in
	// the error message, so the number a rejected config is told to use is one
	// that will actually work.
	planningBytesPerURL = 256

	// 16 hex chars is the floor we accept for a bearer token. Anything shorter
	// is almost certainly a placeholder that was never replaced.
	minTokenLength = 16
	// The IndexNow spec allows 8-128 characters of [A-Za-z0-9-] for a key, and
	// the same string names the key file. A key outside that shape is refused
	// by the engine with 403 even when the local key check passes, so a config
	// that carries one is rejected here instead of failing per request.
	minKeyLength = 8
	maxKeyLength = 128
	// maxValueHint bounds how much of a rejected value an error echoes, so a
	// pasted blob cannot flood the log.
	maxValueHint = 64
	// maxKeyHint keeps a key echo to a few characters: enough to find the
	// entry, not enough to be a copy of the key.
	maxKeyHint = 4
)

var (
	// indexNowKeyPattern is the key shape the IndexNow spec allows. It is built
	// from the length constants so the two cannot drift apart.
	indexNowKeyPattern = regexp.MustCompile(fmt.Sprintf(`^[A-Za-z0-9-]{%d,%d}$`, minKeyLength, maxKeyLength))
	// hostLabelPattern matches one DNS label: letters, digits and inner
	// hyphens, never a leading or trailing hyphen.
	hostLabelPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
)

func loadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}

	return parseConfig(raw)
}

// parseConfig validates config bytes that have no path yet. Reading is split
// from validating because `site add` writes a file it has just edited: it holds
// the bytes and not a file, and the two must agree on what a valid config is or
// that command can write a file the service then refuses to start on.
func parseConfig(raw []byte) (*Config, error) {
	var cfg Config
	decoder := yaml.NewDecoder(strings.NewReader(string(raw)))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	if cfg.Listen == "" {
		cfg.Listen = defaultListen
	}
	if cfg.IndexNowEndpoint == "" {
		cfg.IndexNowEndpoint = defaultEndpoint
	}
	if err := cfg.Limits.applyDefaults(); err != nil {
		return nil, err
	}
	if err := cfg.applyHistoryDefaults(); err != nil {
		return nil, err
	}
	if err := cfg.checkAdmin(); err != nil {
		return nil, err
	}
	if len(cfg.Sites) == 0 {
		return nil, fmt.Errorf("config lists no sites")
	}

	seenToken := make(map[string]string, len(cfg.Sites))
	seenHost := make(map[string]bool, len(cfg.Sites))

	for i := range cfg.Sites {
		site := &cfg.Sites[i]

		if site.Host == "" || site.IndexNowKey == "" {
			return nil, fmt.Errorf("site %d needs host and indexnow_key", i+1)
		}

		// A host with a scheme, port or path still produces a plausible
		// key_location, but the URLs the engine compares against parse to a
		// different hostname, so every submission comes back host_mismatch
		// while the local check stays green. Refuse it at startup.
		host, err := normalizeHost(site.Host)
		if err != nil {
			return nil, fmt.Errorf(
				"site %d: host %q is not a bare hostname (%v); use only the hostname, for example example.com",
				i+1, hint(site.Host, maxValueHint), err,
			)
		}

		if !indexNowKeyPattern.MatchString(site.IndexNowKey) {
			return nil, fmt.Errorf(
				"site %s: indexnow_key %q must be %d to %d characters of A-Z, a-z, 0-9 or -",
				host, hint(site.IndexNowKey, maxKeyHint), minKeyLength, maxKeyLength,
			)
		}

		// Store the lowercase form: it is what the engine compares a URL's
		// hostname against, and it keeps the duplicate check honest.
		site.Host = host

		if len(site.Token) < minTokenLength {
			return nil, fmt.Errorf(
				"site %s needs a token of at least %d characters (generate one with: openssl rand -hex 32)",
				site.Host, minTokenLength,
			)
		}
		if other, taken := seenToken[site.Token]; taken {
			return nil, fmt.Errorf("sites %s and %s share a token", other, site.Host)
		}
		if seenHost[site.Host] {
			return nil, fmt.Errorf("host %s is listed twice", site.Host)
		}

		seenToken[site.Token] = site.Host
		seenHost[site.Host] = true

		if site.KeyLocation == "" {
			site.KeyLocation = fmt.Sprintf("https://%s/%s.txt", site.Host, site.IndexNowKey)
		}

		// IndexNow proves ownership by fetching the key from the host being
		// submitted for, so a key file served from anywhere else is refused with
		// 422 no matter what it contains. That is a property of the
		// configuration and needs no network to detect, which is why it is
		// checked here rather than on the submission path.
		if err := checkKeyLocationHost(*site); err != nil {
			return nil, fmt.Errorf("site %s: %w", site.Host, err)
		}

		// The same paragraph of the spec scopes a key to the directory its file
		// is served from, so the scope is read from the final key_location
		// rather than configured separately.
		site.PathScope = keyPathScope(site.KeyLocation)
	}

	return &cfg, nil
}

// applyHistoryDefaults fills in the ledger's retention and refuses a value that
// cannot mean anything. A zero is "not set" and takes the default, the same rule
// the limits follow, so an omitted history_days is not a mistake.
//
// It runs whether or not db_path is set: a history_days left in place after
// db_path was removed is harmless, and refusing it would make turning the ledger
// off a two-line edit.
func (c *Config) applyHistoryDefaults() error {
	if c.HistoryDays == 0 {
		c.HistoryDays = defaultHistoryDays
	}

	if c.HistoryDays < 1 || c.HistoryDays > maxHistoryDays {
		return fmt.Errorf(
			"history_days is %d; it has to be between 1 and %d",
			c.HistoryDays, maxHistoryDays,
		)
	}

	return nil
}

// applyDefaults fills in the submission limits and refuses a pair that cannot
// work. A zero value means "not set" and takes the default, which is what an
// omitted limits block decodes to.
func (l *Limits) applyDefaults() error {
	if l.MaxURLs == 0 {
		l.MaxURLs = defaultMaxURLs
	}
	if l.MaxBodyBytes == 0 {
		l.MaxBodyBytes = defaultMaxBodyBytes
	}

	if l.MaxURLs < 1 || l.MaxURLs > specMaxURLsPerRequest {
		return fmt.Errorf(
			"limits.max_urls_per_request is %d; it has to be between 1 and %d, the ceiling IndexNow documents",
			l.MaxURLs, specMaxURLsPerRequest,
		)
	}
	if l.MaxBodyBytes < 1 || l.MaxBodyBytes > maxBodyBytesCeiling {
		return fmt.Errorf(
			"limits.max_body_bytes is %d; it has to be between 1 and %d",
			l.MaxBodyBytes, maxBodyBytesCeiling,
		)
	}

	// The two are one decision: a body that cannot carry maxURLs entries makes
	// every full batch a 413, and the caller has no way to see that from the
	// count alone.
	if least := l.MaxURLs * minJSONBytesPerURL; l.MaxBodyBytes < least {
		return fmt.Errorf(
			"limits.max_body_bytes is %d but max_urls_per_request is %d, which needs at least %d bytes even for bare URLs; size it at about %d bytes per URL, so %d here",
			l.MaxBodyBytes, l.MaxURLs, least, planningBytesPerURL, l.MaxURLs*planningBytesPerURL,
		)
	}

	return nil
}

// normalizeHost accepts a bare DNS hostname and returns it lowercased. Anything
// that would make key_location or the engine's host comparison wrong is
// refused, and the returned error says which part of the value is at fault.
func normalizeHost(raw string) (string, error) {
	if raw != strings.TrimSpace(raw) || strings.ContainsAny(raw, " \t\r\n") {
		return "", errors.New("it contains whitespace")
	}

	host := strings.ToLower(raw)

	if strings.Contains(host, "://") {
		return "", errors.New("it starts with a scheme")
	}
	if strings.Contains(host, ":") {
		return "", errors.New("it includes a port")
	}
	if strings.ContainsAny(host, "/?#") {
		return "", errors.New("it includes a path, query or fragment")
	}
	if strings.HasSuffix(host, ".") {
		return "", errors.New("it ends with a dot")
	}

	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return "", errors.New("it needs at least two labels")
	}
	for _, label := range labels {
		if label == "" {
			return "", errors.New("it has an empty label")
		}
		if !hostLabelPattern.MatchString(label) {
			return "", errors.New("it has characters that are not allowed in a hostname")
		}
	}

	return host, nil
}

// hint truncates a value for an error message. The ellipsis makes the
// truncation visible, so a shortened value is never mistaken for the real one.
func hint(value string, max int) string {
	if len(value) <= max {
		return value
	}
	return value[:max] + "..."
}

// keyPathScope returns the directory a key file is served from, as an absolute
// path with a trailing slash: /catalog/key.txt -> /catalog/, /key.txt -> /,
// /a/b/key.txt -> /a/b/. It keeps the path only, so a query or fragment on the
// key_location cannot widen the scope.
func keyPathScope(keyLocation string) string {
	parsed, err := url.Parse(keyLocation)
	if err != nil {
		// checkKeyLocationHost has already refused an unparseable key_location,
		// so this is unreachable. An empty scope means no path restriction, which
		// is the safe reading: it refuses nothing the host check allowed.
		return ""
	}

	if parsed.Path == "" || parsed.Path == "/" {
		return "/"
	}

	return strings.TrimSuffix(pathpkg.Dir(parsed.Path), "/") + "/"
}

// checkKeyLocationHost refuses a key_location that cannot answer for the site's
// host. Both sides are compared in canonical form, so case and a trailing dot
// do not matter.
func checkKeyLocationHost(site Site) error {
	parsed, err := url.Parse(site.KeyLocation)
	if err != nil {
		return fmt.Errorf("key_location %q is not a URL", site.KeyLocation)
	}

	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("key_location %q must be an http or https URL", site.KeyLocation)
	}

	found := parsed.Hostname()
	if found == "" {
		return fmt.Errorf("key_location %q has no host", site.KeyLocation)
	}

	got, want := canonicalHost(found), canonicalHost(site.Host)
	if got != want {
		return fmt.Errorf(
			"key_location %q is served from %s, but the site is %s; the key file has to be on the host that is submitted for",
			site.KeyLocation, got, want,
		)
	}

	return nil
}

// checkAdmin refuses a UI without a place to keep its own state.
//
// The admin panel stores a password hash and the key that signs its session
// cookies, and both live in the ledger's database. Without db_path there is
// nowhere to put them, and the alternatives are worse than refusing: a password
// hash in config.yaml would put it in the file that holds every site token, and a
// hash regenerated per process would log the operator out on every restart.
func (c *Config) checkAdmin() error {
	if c.AdminListen == "" {
		return nil
	}

	if c.DBPath == "" {
		return fmt.Errorf(
			"admin_listen is %q but db_path is not set; the panel keeps its password hash and its session key in the ledger's database, so it needs one",
			c.AdminListen,
		)
	}

	if c.AdminListen == c.Listen {
		return fmt.Errorf(
			"admin_listen and listen are both %q; the admin panel is served on its own listener so the port Workers call never answers HTML",
			c.AdminListen,
		)
	}

	return nil
}

// historyRetention turns the configured days into the duration the ledger wants.
// It is one place so cmdServe and admin set-password cannot disagree about it.
func historyRetention(cfg *Config) time.Duration {
	return time.Duration(cfg.HistoryDays) * 24 * time.Hour
}
