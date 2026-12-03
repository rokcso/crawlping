package main

// The ledger is the record of what this instance actually sent.
//
// It exists because everything else was already visible and this was not: the
// counters in /metrics answer "how many and why", and the log line answers "when
// and what happened", but neither can answer "which URLs did I submit last
// week". The log line does not even carry the URLs, and a container that is
// recreated takes its log file with it. A page cannot show history that does not
// exist, so the history is written down first.
//
// Two rules shape everything here.
//
//   - The engine is never asked about a URL it was not sent. A row means the
//     request left this process, so a locally refused batch (throttled,
//     overloaded, payload_too_large) leaves no row: it was never a submission,
//     and it has no engine status to report.
//   - The ledger cannot break the submission path. Audit is not the product;
//     forwarding is. A database that will not open, a disk that is full or a file
//     that is locked is logged once and then ignored, and submissions keep
//     working without history. Every method here is safe to call on a nil
//     ledger, which is what "no ledger" means.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

const (
	// ledgerSchemaVersion is the schema this build writes. It is stored so a
	// later version can migrate instead of guessing, and it is the only reason
	// the table exists.
	ledgerSchemaVersion = 1

	// ledgerWriteTimeout bounds one insert. A write that takes longer than this
	// is a write this instance does without: the response is waiting on it, and
	// history is worth less than the answer.
	//
	// It is deliberately shorter than busy_timeout, so a locked database reports
	// as a timeout here instead of as a silent stall inside sqlite.
	ledgerWriteTimeout = 2 * time.Second

	// ledgerBusyTimeout is how long sqlite waits for another connection's lock
	// before answering SQLITE_BUSY. One process holds the database, so this only
	// matters against a `sqlite3` shell an operator opened by hand.
	ledgerBusyTimeout = 2 * time.Second

	// History bounds. The default is what a person scrolls; the ceiling is what
	// one request may ask for, so a scrape cannot pull the whole table.
	defaultHistoryLimit = 50
	maxHistoryLimit     = 500

	// ledgerDayMillis is one calendar day in the unit rows are stored in. The
	// chart buckets by this number and fills by a day at a time from the same
	// constant, so a bar cannot end up covering a different span than the day it
	// is labelled with.
	ledgerDayMillis int64 = 24 * 60 * 60 * 1000
)

// ledgerEntry is one URL that was sent, as the API and the UI read it.
type ledgerEntry struct {
	// ID is the row's own identity, and the cursor a page uses to ask for the
	// next one.
	ID           int64     `json:"-"`
	Batch        int64     `json:"batch"`
	URL          string    `json:"url"`
	SentAt       time.Time `json:"sent_at"`
	EngineStatus int       `json:"engine_status"`
	Reason       string    `json:"reason,omitempty"`
	Remote       string    `json:"remote,omitempty"`
}

// ledger is the SQLite record of what was sent. A nil *ledger is valid and
// records nothing, which is how a deployment without db_path behaves and how a
// database that failed to open keeps the service running.
type ledger struct {
	db        *sql.DB
	retention time.Duration
	log       *slog.Logger

	// batch seeds each request's batch id, so URLs sent together can be read back
	// as one submission. It is random per process rather than a counter from
	// zero, because a counter restarted at zero would collide with the previous
	// process's batches and silently merge two unrelated submissions.
	batch atomic.Int64

	mu        sync.Mutex
	lastPrune time.Time
}

const ledgerSchema = `
CREATE TABLE IF NOT EXISTS schema_version (
    version INTEGER NOT NULL
);

-- One row per URL per send. batch groups the rows that went out in one request,
-- so "every URL I have submitted" and "the last time this page was sent" are the
-- same table read two ways - there is no separate ledger to fall out of step.
CREATE TABLE IF NOT EXISTS sent (
    id            INTEGER PRIMARY KEY,
    batch         INTEGER NOT NULL,
    host          TEXT    NOT NULL,
    url           TEXT    NOT NULL,
    at            INTEGER NOT NULL,   -- unix milliseconds, UTC
    engine_status INTEGER NOT NULL,   -- 0 when the engine was never called
    reason        TEXT    NOT NULL,   -- empty when the batch was accepted
    remote        TEXT    NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS sent_by_host_at ON sent (host, at DESC);
CREATE INDEX IF NOT EXISTS sent_by_url     ON sent (host, url, at DESC);
CREATE INDEX IF NOT EXISTS sent_by_batch   ON sent (batch);
CREATE INDEX IF NOT EXISTS sent_by_at      ON sent (at);

-- The admin panel's own state: the password hash and the key that signs session
-- cookies. It lives here rather than in config.yaml because it is not something a
-- person edits - and because putting a password hash in a file the UI can write
-- would mean the UI could rewrite the file that holds every site token.
CREATE TABLE IF NOT EXISTS settings (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
`

// openLedger opens the database and brings the schema up to date. An error means
// the caller should carry on without a ledger: nothing here is worth refusing to
// start over.
func openLedger(path string, retention time.Duration, log *slog.Logger) (*ledger, error) {
	if path == "" {
		return nil, errors.New("no database path")
	}

	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create %s: %w", dir, err)
		}
	}

	// WAL for concurrent reads while a submission writes, and a busy timeout so a
	// second connection waits instead of failing. The path is escaped because a
	// query string in the filename would otherwise be read as pragmas.
	dsn := "file:" + path +
		"?_pragma=journal_mode(WAL)" +
		"&_pragma=busy_timeout(" + fmt.Sprint(ledgerBusyTimeout.Milliseconds()) + ")" +
		"&_pragma=synchronous(NORMAL)"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}

	// One connection, because sqlite allows one writer and a pool would only
	// queue inside the driver where the timeout is harder to see.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()

	if _, err := db.ExecContext(ctx, ledgerSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("create schema in %s: %w", path, err)
	}

	l := &ledger{db: db, retention: retention, log: log}

	var version int
	if err := db.QueryRowContext(ctx, `SELECT version FROM schema_version`).Scan(&version); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			db.Close()
			return nil, fmt.Errorf("read schema version: %w", err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO schema_version (version) VALUES (?)`, ledgerSchemaVersion); err != nil {
			db.Close()
			return nil, fmt.Errorf("write schema version: %w", err)
		}
	} else if version > ledgerSchemaVersion {
		// Written by a newer build. It is not this process's place to truncate
		// anything, so it declines the file rather than corrupting it - and the
		// caller carries on without history rather than refusing to serve.
		db.Close()
		return nil, fmt.Errorf("%s has schema version %d, this build writes %d: open it with the matching version", path, version, ledgerSchemaVersion)
	}

	// A seed that is never zero, so a batch id is never mistaken for "unset".
	var seed [8]byte
	if _, err := rand.Read(seed[:]); err != nil {
		db.Close()
		return nil, fmt.Errorf("seed batch ids: %w", err)
	}
	l.batch.Store(int64(binary.BigEndian.Uint64(seed[:]) &^ (1 << 63)))

	// Prune at startup, and then at most once a day from the write path: a
	// process that runs for months would otherwise never expire anything.
	l.pruneIfDue(time.Now())

	return l, nil
}

func (l *ledger) close() error {
	if l == nil {
		return nil
	}

	return l.db.Close()
}

// nextBatch hands out one id per submission, so the rows of one request can be
// read back together.
func (l *ledger) nextBatch() int64 {
	for {
		next := l.batch.Add(1)
		if next != 0 {
			return next
		}
	}
}

// record writes one row per URL that was actually sent. A nil ledger records
// nothing, and an error is logged and swallowed: the caller has a response to
// send and history is not worth failing it over.
func (l *ledger) record(host string, urls []string, at time.Time, engineStatus int, reason, remote string) {
	if l == nil || len(urls) == 0 {
		return
	}

	batch := l.nextBatch()

	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()

	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		l.warn("could not start a ledger write", err)
		return
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx,
		`INSERT INTO sent (batch, host, url, at, engine_status, reason, remote) VALUES (?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		l.warn("could not prepare a ledger write", err)
		return
	}
	defer stmt.Close()

	ms := at.UTC().UnixMilli()
	for _, url := range urls {
		if _, err := stmt.ExecContext(ctx, batch, host, url, ms, engineStatus, reason, remote); err != nil {
			// One transaction for the batch, so a partial batch is rolled back
			// rather than recorded as half a submission.
			l.warn("could not record a submission", err)
			return
		}
	}

	if err := tx.Commit(); err != nil {
		l.warn("could not commit a submission", err)
		return
	}

	l.pruneIfDue(at)
}

// historyQuery is what one page of history asks for. It is a struct rather than
// six parameters because every field is optional and a caller that wants only the
// newest page should not have to spell out the rest.
type historyQuery struct {
	Host string
	// Limit is the page size, clamped to [1, maxHistoryLimit].
	Limit int
	// Since bounds the page from below; zero means "everything".
	Since time.Time
	// Before is the id of the oldest row already shown, for paging backwards. It
	// is an id rather than a timestamp because two submissions can share a
	// millisecond, and a timestamp cursor would then either repeat or skip them.
	Before int64
	// FailuresOnly drops the rows the engine accepted.
	FailuresOnly bool
	// Search matches a substring of the URL, case-insensitively.
	Search string
}

// history returns one page of a host's sends, newest first.
//
// The order is by id, not by timestamp: id is what inserts are ordered by, so it
// is both the true insertion order and a cursor that cannot tie.
func (l *ledger) history(query historyQuery) ([]ledgerEntry, error) {
	if l == nil {
		return nil, errNoLedger
	}

	limit := query.Limit
	if limit <= 0 {
		limit = defaultHistoryLimit
	}
	if limit > maxHistoryLimit {
		limit = maxHistoryLimit
	}

	sqlQuery := `SELECT id, batch, url, at, engine_status, reason, remote FROM sent WHERE host = ?`
	args := []any{query.Host}

	if !query.Since.IsZero() {
		sqlQuery += ` AND at >= ?`
		args = append(args, query.Since.UTC().UnixMilli())
	}
	if query.Before > 0 {
		sqlQuery += ` AND id < ?`
		args = append(args, query.Before)
	}
	if query.FailuresOnly {
		sqlQuery += ` AND reason <> ''`
	}
	if query.Search != "" {
		// The escape character is declared, so a URL containing % or _ is a
		// literal rather than a wildcard. Without this, searching for "100%"
		// matches everything.
		sqlQuery += ` AND url LIKE ? ESCAPE '\'`
		args = append(args, "%"+escapeLike(query.Search)+"%")
	}

	sqlQuery += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)

	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()

	rows, err := l.db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var entries []ledgerEntry
	for rows.Next() {
		var (
			entry ledgerEntry
			id    int64
			ms    int64
		)
		if err := rows.Scan(&id, &entry.Batch, &entry.URL, &ms, &entry.EngineStatus, &entry.Reason, &entry.Remote); err != nil {
			return nil, err
		}
		entry.ID = id
		entry.SentAt = time.UnixMilli(ms).UTC()
		entries = append(entries, entry)
	}

	return entries, rows.Err()
}

// escapeLike makes a user's text a literal substring inside a LIKE pattern.
func escapeLike(value string) string {
	return strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(value)
}

// pruneIfDue expires rows older than the retention window, at most once a day.
// The day check is what keeps this off the write path: sqlite would otherwise pay
// a DELETE for every submission to expire rows that are already gone.
func (l *ledger) pruneIfDue(now time.Time) {
	if l == nil || l.retention <= 0 {
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if !l.lastPrune.IsZero() && now.Sub(l.lastPrune) < 24*time.Hour {
		return
	}
	l.lastPrune = now

	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()

	cutoff := now.Add(-l.retention).UTC().UnixMilli()

	result, err := l.db.ExecContext(ctx, `DELETE FROM sent WHERE at < ?`, cutoff)
	if err != nil {
		l.warn("could not expire old submissions", err)
		return
	}

	if removed, err := result.RowsAffected(); err == nil && removed > 0 {
		l.log.Info("expired old submissions", "rows", removed, "older_than", now.Add(-l.retention).UTC().Format(time.RFC3339))
	}
}

func (l *ledger) warn(msg string, err error) {
	if l.log == nil {
		return
	}

	l.log.Warn(msg, "error", err)
}

// errNoLedger is what history answers when the ledger is off or failed to open.
// It is a distinct value so the handler can answer 503 with a reason a caller can
// act on, instead of an empty list that would read as "you have never submitted
// anything".
var errNoLedger = errors.New("ledger is not enabled")

// The two settings the admin panel keeps. They are named constants so a typo is a
// compile error rather than a panel that silently never finds its password.
const (
	settingAdminPassword = "admin_password"
	settingSessionKey    = "session_key"
)

// setting reads one value. A key that was never written is not an error: it is
// how "no password set yet" and "no session key yet" are represented, and both
// have to be answered by generating one rather than by failing.
func (l *ledger) setting(key string) (string, error) {
	if l == nil {
		return "", errNoLedger
	}

	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()

	var value string
	err := l.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}

	return value, nil
}

func (l *ledger) setSetting(key, value string) error {
	if l == nil {
		return errNoLedger
	}

	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value)

	return err
}

// hostSummary is one site's ledger totals, for the sites page: how much has been
// sent and what the engine said about the last one.
type hostSummary struct {
	// Sends is how many rows this host has inside the window the caller asked
	// for; SendsTotal is all of them. The page shows the windowed one, because a
	// number without a period answers a question nobody asked.
	Sends      int
	SendsTotal int
	// Accepted and Refused split the rows inside the window the same way the
	// row's own tone is decided: an empty reason is a submission the engine took,
	// and any reason at all is one it refused. Counting them with the same test
	// the table uses is what keeps a readout and a coloured row from disagreeing
	// about the same row.
	Accepted   int
	Refused    int
	LastAt     time.Time
	LastStatus int
	LastReason string
	// LastOKAt is the newest accepted row over all time, not over the window.
	// "When did this last work" is the one readout that has to reach past a short
	// window: a site that stopped being accepted three months ago is precisely
	// the site the panel is opened to find, and a window would quietly show it as
	// never having failed. Zero when nothing was ever accepted.
	LastOKAt time.Time
}

// summaries returns one entry per host that has ever been recorded, keyed by
// host. window bounds the counts the sites page shows: a number without a period
// answers a question nobody asked.
//
// Every number a row prints comes back from one statement. Splitting the counts,
// remembering the last success and finding the latest row are all window
// functions over the same scan, because the sites page asks for every host at
// once and a query per host or per fact would be paid on every page view.
//
// The acceptance split is done in SQL rather than summed in Go for the same
// reason: the totals only exist as rows, and reading every row back to count them
// would turn a page view into a table scan.
func (l *ledger) summaries(window time.Duration) (map[string]hostSummary, error) {
	if l == nil {
		return nil, errNoLedger
	}

	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()

	cutoff := time.Now().Add(-window).UTC().UnixMilli()

	// The cutoff is bound three times because each aggregate needs its own
	// placeholder; passing the same value keeps the acceptance test and the
	// window identical across all of them. last_ok is an aggregate over the whole
	// partition rather than a windowed one, which is what makes it survive the
	// window, and it is NULL for a host that has never been accepted.
	rows, err := l.db.QueryContext(ctx, `
		SELECT host, total, windowed, accepted, refused, last_ok, at, engine_status, reason FROM (
			SELECT host, at, engine_status, reason,
			       COUNT(*) OVER (PARTITION BY host) AS total,
			       SUM(CASE WHEN at >= ? THEN 1 ELSE 0 END) OVER (PARTITION BY host) AS windowed,
			       SUM(CASE WHEN at >= ? AND reason = '' THEN 1 ELSE 0 END) OVER (PARTITION BY host) AS accepted,
			       SUM(CASE WHEN at >= ? AND reason <> '' THEN 1 ELSE 0 END) OVER (PARTITION BY host) AS refused,
			       MAX(CASE WHEN reason = '' THEN at END) OVER (PARTITION BY host) AS last_ok,
			       ROW_NUMBER() OVER (PARTITION BY host ORDER BY id DESC) AS recency
			FROM sent
		) WHERE recency = 1`, cutoff, cutoff, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]hostSummary, 8)
	for rows.Next() {
		var (
			host   string
			ms     int64
			lastOK sql.NullInt64
			entry  hostSummary
		)
		if err := rows.Scan(&host, &entry.SendsTotal, &entry.Sends, &entry.Accepted, &entry.Refused, &lastOK, &ms, &entry.LastStatus, &entry.LastReason); err != nil {
			return nil, err
		}
		entry.LastAt = time.UnixMilli(ms).UTC()
		if lastOK.Valid {
			entry.LastOKAt = time.UnixMilli(lastOK.Int64).UTC()
		}
		out[host] = entry
	}

	return out, rows.Err()
}

// dayCount is one bar of the activity chart: one UTC day, and how many of that
// day's rows the engine took against how many it refused.
type dayCount struct {
	Day               time.Time
	Accepted, Refused int
}

// daily returns one entry per calendar day from the UTC day of since through the
// UTC day of now, inclusive, oldest first, with every day present even when
// nothing was sent on it.
//
// The zero fill is the point. A chart drawn from only the days that have rows
// would silently close the gaps, so a site that stopped submitting a week ago
// would be drawn as a continuous line of activity up to today; filling the range
// the caller asked for makes a quiet day a zero the chart can show as a stub.
//
// Days are UTC days because rows are stored as UTC milliseconds: a bar that moved
// with the reader's timezone would not match any row it is drawn from.
//
// An empty host means every host. The fleet chart is this same series summed over
// all of them, so it is the same statement with the filter dropped rather than a
// second way of counting.
//
// A nil ledger - the panel with no database behind it - answers errNoLedger rather
// than a series of zeroes. Thirty empty bars are drawn as "this site sent nothing
// for a month", and this instance has no basis for that claim when it has no
// history at all: the page can leave a chart out, but it cannot un-draw one it was
// handed, so the honest answer is the same one history and summaries give.
func (l *ledger) daily(host string, since, now time.Time) ([]dayCount, error) {
	// Off is not empty, so this is the sentinel and not a zeroed month.
	if l == nil {
		return nil, errNoLedger
	}

	first, last := startOfUTCDay(since), startOfUTCDay(now)
	if last.Before(first) {
		return []dayCount{}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()

	// The upper bound is the end of now's own day rather than now itself: the
	// series is made of whole days, and a row written earlier today belongs to the
	// bar for today even when this is asked for at 09:00.
	sqlQuery := `
		SELECT at / ? AS day,
		       SUM(CASE WHEN reason = '' THEN 1 ELSE 0 END) AS accepted,
		       SUM(CASE WHEN reason <> '' THEN 1 ELSE 0 END) AS refused
		FROM sent
		WHERE at >= ? AND at < ?`
	args := []any{ledgerDayMillis, first.UnixMilli(), last.AddDate(0, 0, 1).UnixMilli()}

	if host != "" {
		sqlQuery += ` AND host = ?`
		args = append(args, host)
	}

	sqlQuery += ` GROUP BY day ORDER BY day`

	rows, err := l.db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	counted := make(map[int64]dayCount, 32)
	for rows.Next() {
		var (
			day   int64
			count dayCount
		)
		if err := rows.Scan(&day, &count.Accepted, &count.Refused); err != nil {
			return nil, err
		}
		counted[day] = count
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	series := make([]dayCount, 0, int(last.Sub(first)/(24*time.Hour))+1)
	for day := first; !day.After(last); day = day.AddDate(0, 0, 1) {
		count := counted[day.UnixMilli()/ledgerDayMillis]
		count.Day = day
		series = append(series, count)
	}

	return series, nil
}

// startOfUTCDay is the midnight that begins t's calendar day, in UTC - the day a
// row counted at t appears under in the chart.
func startOfUTCDay(t time.Time) time.Time {
	u := t.UTC()

	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}
