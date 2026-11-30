package main

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The ledger's two promises are tested here: it records what was sent and only
// what was sent, and a ledger that is off, broken or written by a newer build
// never stops the service from answering.

func testLedger(t *testing.T, retention time.Duration) *ledger {
	t.Helper()

	path := filepath.Join(t.TempDir(), "crawlping.db")
	opened, err := openLedger(path, retention, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	t.Cleanup(func() { opened.close() })

	return opened
}

func TestLedgerRecordsOneRowPerURL(t *testing.T) {
	opened := testLedger(t, 90*24*time.Hour)
	at := time.Now()

	opened.record("example.com", []string{"https://example.com/a", "https://example.com/b"}, at, 200, "", "127.0.0.1:1234")

	entries, err := opened.history(historyQuery{Host: "example.com", Limit: 0, Since: time.Time{}})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want one row per url", len(entries))
	}

	// One request, one batch id, so the two rows can be read back together.
	if entries[0].Batch != entries[1].Batch {
		t.Fatalf("batch ids differ within one submission: %d and %d", entries[0].Batch, entries[1].Batch)
	}
	if entries[0].Batch == 0 {
		t.Fatal("batch id is zero, which is reserved for unset")
	}
	if entries[0].EngineStatus != 200 {
		t.Fatalf("engine status = %d, want 200", entries[0].EngineStatus)
	}
}

func TestLedgerGivesEverySubmissionItsOwnBatch(t *testing.T) {
	opened := testLedger(t, 90*24*time.Hour)

	opened.record("example.com", []string{"https://example.com/a"}, time.Now(), 200, "", "")
	opened.record("example.com", []string{"https://example.com/a"}, time.Now(), 200, "", "")

	entries, err := opened.history(historyQuery{Host: "example.com", Limit: 0, Since: time.Time{}})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	if entries[0].Batch == entries[1].Batch {
		t.Fatalf("two submissions share batch id %d", entries[0].Batch)
	}
}

func TestLedgerKeepsHostsApart(t *testing.T) {
	opened := testLedger(t, 90*24*time.Hour)

	opened.record("a.example", []string{"https://a.example/x"}, time.Now(), 200, "", "")
	opened.record("b.example", []string{"https://b.example/y"}, time.Now(), 200, "", "")

	a, err := opened.history(historyQuery{Host: "a.example", Limit: 0, Since: time.Time{}})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(a) != 1 || a[0].URL != "https://a.example/x" {
		t.Fatalf("a.example history = %+v, want only its own url", a)
	}
}

func TestLedgerRecordsARefusalWithItsReason(t *testing.T) {
	// A rejected submission is exactly what an operator needs to find later: the
	// engine answered, so it belongs in the ledger with the reason it gave.
	opened := testLedger(t, 90*24*time.Hour)

	opened.record("example.com", []string{"https://example.com/a"}, time.Now(), 403, reasonKeyRejected, "")

	entries, err := opened.history(historyQuery{Host: "example.com", Limit: 0, Since: time.Time{}})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	if entries[0].EngineStatus != 403 || entries[0].Reason != reasonKeyRejected {
		t.Fatalf("entry = %+v, want the engine's 403 and reason preserved", entries[0])
	}
}

func TestLedgerHistoryHonoursLimitAndSince(t *testing.T) {
	opened := testLedger(t, 90*24*time.Hour)
	now := time.Now()

	opened.record("example.com", []string{"https://example.com/old"}, now.Add(-2*time.Hour), 200, "", "")
	opened.record("example.com", []string{"https://example.com/new"}, now, 200, "", "")

	newest, err := opened.history(historyQuery{Host: "example.com", Limit: 1, Since: time.Time{}})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(newest) != 1 || newest[0].URL != "https://example.com/new" {
		t.Fatalf("limit 1 = %+v, want the newest row only", newest)
	}

	recent, err := opened.history(historyQuery{Host: "example.com", Limit: 0, Since: now.Add(-time.Hour)})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(recent) != 1 || recent[0].URL != "https://example.com/new" {
		t.Fatalf("since an hour ago = %+v, want only the recent row", recent)
	}
}

func TestLedgerExpiresRowsPastRetention(t *testing.T) {
	opened := testLedger(t, time.Hour)

	opened.record("example.com", []string{"https://example.com/old"}, time.Now().Add(-48*time.Hour), 200, "", "")

	// The first prune ran at open, before this row existed, and the day guard
	// keeps the next one from running. Forgetting the guard is what this asserts
	// against: the row is expired by the explicit call below.
	opened.lastPrune = time.Time{}
	opened.pruneIfDue(time.Now())

	entries, err := opened.history(historyQuery{Host: "example.com", Limit: 0, Since: time.Time{}})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("entries = %d, want the row past retention gone", len(entries))
	}
}

func TestLedgerPrunesAtMostOnceADay(t *testing.T) {
	opened := testLedger(t, time.Hour)
	now := time.Now()

	opened.record("example.com", []string{"https://example.com/old"}, now.Add(-48*time.Hour), 200, "", "")

	// A prune already ran at open with this cheap clock, so the next call inside
	// the day must do nothing - otherwise every submission pays a DELETE.
	opened.lastPrune = now.Add(-time.Minute)
	opened.pruneIfDue(now)

	entries, err := opened.history(historyQuery{Host: "example.com", Limit: 0, Since: time.Time{}})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want the row kept because the day has not passed", len(entries))
	}
}

func TestNilLedgerRecordsNothingAndSaysSo(t *testing.T) {
	// This is the deployment without db_path, and the deployment whose database
	// failed to open. Neither may panic, and history must be able to tell the
	// caller that nothing was recorded rather than answer an empty list.
	var missing *ledger

	missing.record("example.com", []string{"https://example.com/a"}, time.Now(), 200, "", "")

	if _, err := missing.history(historyQuery{Host: "example.com", Limit: 0, Since: time.Time{}}); !errors.Is(err, errNoLedger) {
		t.Fatalf("history error = %v, want errNoLedger", err)
	}
	if err := missing.close(); err != nil {
		t.Fatalf("closing a nil ledger: %v", err)
	}
}

func TestLedgerRefusesASchemaFromANewerBuild(t *testing.T) {
	// A downgrade must not silently write a schema it does not understand. The
	// ledger declines the file and the caller serves without history.
	path := filepath.Join(t.TempDir(), "crawlping.db")

	opened, err := openLedger(path, time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := opened.db.Exec(`UPDATE schema_version SET version = ?`, ledgerSchemaVersion+1); err != nil {
		t.Fatalf("bump schema: %v", err)
	}
	opened.close()

	if _, err := openLedger(path, time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil {
		t.Fatal("a schema from a newer build was accepted")
	}
}

func TestLedgerReportsAnUnusablePath(t *testing.T) {
	// A file where the directory should be: the failure an operator actually hits
	// when they point db_path at something that is not a directory.
	blocker := filepath.Join(t.TempDir(), "blocked")
	if err := writeInitFile(blocker, []byte("not a directory"), 0o600, true); err != nil {
		t.Fatalf("write blocker: %v", err)
	}

	if _, err := openLedger(filepath.Join(blocker, "crawlping.db"), time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil {
		t.Fatal("a path under a regular file was accepted")
	}
}

func TestLedgerSurvivesAReopen(t *testing.T) {
	// The point of the ledger over the log: a new process reads what the old one
	// wrote. This is the whole reason a database was worth adding.
	path := filepath.Join(t.TempDir(), "crawlping.db")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	first, err := openLedger(path, 90*24*time.Hour, log)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	first.record("example.com", []string{"https://example.com/a"}, time.Now(), 200, "", "")
	first.close()

	second, err := openLedger(path, 90*24*time.Hour, log)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer second.close()

	entries, err := second.history(historyQuery{Host: "example.com", Limit: 0, Since: time.Time{}})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("entries after reopen = %d, want the row the first process wrote", len(entries))
	}
}

func TestSubmitStillAnswersWhenTheLedgerIsBroken(t *testing.T) {
	// The rule the ledger lives under: audit never breaks forwarding. A nil
	// ledger is what a failed open leaves behind, and a submission through it must
	// be a normal 200 - not a 500, and not a silent no-op that skips the engine.
	engine := newFakeEngine(t, 200)
	srv := newTestServer(t, engine)
	srv.ledger = nil

	recorder, body := post(t, srv, `{"urls":["https://example.com/a"]}`, "Bearer "+testToken)
	if recorder.Code != 200 {
		t.Fatalf("submit without a ledger: status = %d, want 200", recorder.Code)
	}
	if submitted, _ := body["submitted"].(float64); submitted != 1 {
		t.Fatalf("submitted = %v, want 1", body["submitted"])
	}
	if got := engine.calls(); got != 1 {
		t.Fatalf("engine calls = %d, want 1", got)
	}
}

func TestSubmitRecordsTheBatchThatReachedTheEngine(t *testing.T) {
	// The ledger has to hold the URLs that were sent, not the ones the caller
	// asked for: cleaning drops duplicates and the window drops repeats, and a
	// history of the request would be a history of the wrong thing.
	engine := newFakeEngine(t, 200)
	srv := newTestServer(t, engine)
	srv.ledger = testLedger(t, 90*24*time.Hour)

	recorder, body := post(t, srv,
		`{"urls":["https://example.com/a","https://example.com/a","https://example.com/b"]}`,
		"Bearer "+testToken)
	if recorder.Code != 200 {
		t.Fatalf("submit: status = %d (%v)", recorder.Code, body)
	}

	entries, err := srv.ledger.history(historyQuery{Host: "example.com", Limit: 0, Since: time.Time{}})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("recorded %d urls, want the 2 that were sent after deduplication", len(entries))
	}
	if got := engine.urls(); len(got) != 2 {
		t.Fatalf("engine saw %d urls, ledger saw %d: they disagree", len(got), len(entries))
	}
}

func TestSubmitRecordsNothingOnALocalRefusal(t *testing.T) {
	// A batch refused here never reached the engine, so it has no engine status
	// and is not a submission. Recording it would put a row in the history that
	// no engine ever saw.
	engine := newFakeEngine(t, 200)
	srv := newTestServer(t, engine)
	srv.ledger = testLedger(t, 90*24*time.Hour)

	// A foreign host is refused before the engine is called.
	recorder, _ := post(t, srv, `{"urls":["https://elsewhere.example/a"]}`, "Bearer "+testToken)
	if recorder.Code != httpStatusFor(submissionResult{Reason: reasonHostMismatch}) {
		t.Fatalf("status = %d, want the local refusal", recorder.Code)
	}

	entries, err := srv.ledger.history(historyQuery{Host: "example.com", Limit: 0, Since: time.Time{}})
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("recorded %d rows for a batch the engine never saw", len(entries))
	}
}

func getHistory(t *testing.T, srv *server, authorization, query string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, "/history"+query, nil)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}

	recorder := httptest.NewRecorder()
	srv.routes().ServeHTTP(recorder, req)

	var decoded map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("history response is not json: %v (%s)", err, recorder.Body.String())
	}

	return recorder, decoded
}

func TestHistoryRequiresTheSitesToken(t *testing.T) {
	engine := newFakeEngine(t, 200)
	srv := newTestServer(t, engine)
	srv.ledger = testLedger(t, 90*24*time.Hour)

	if recorder, _ := getHistory(t, srv, "", ""); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("no token: status = %d, want 401", recorder.Code)
	}

	// A token that is not configured must not name a host either.
	recorder, body := getHistory(t, srv, "Bearer "+strings.Repeat("f", 32), "")
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("unknown token: status = %d, want 401", recorder.Code)
	}
	if _, named := body["host"]; named {
		t.Fatalf("a rejected read still answered a host: %v", body)
	}
}

func TestHistoryAnswersOnlyItsOwnHost(t *testing.T) {
	engine := newFakeEngine(t, 200)
	srv := newTwoSiteServer(t, engine)
	srv.ledger = testLedger(t, 90*24*time.Hour)

	srv.ledger.record("example.com", []string{"https://example.com/a"}, time.Now(), 200, "", "")
	srv.ledger.record("shop.example.org", []string{"https://shop.example.org/b"}, time.Now(), 200, "", "")

	recorder, body := getHistory(t, srv, "Bearer "+testToken, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d (%v)", recorder.Code, body)
	}
	if body["host"] != "example.com" {
		t.Fatalf("host = %v, want the token's own host", body["host"])
	}

	entries, _ := body["entries"].([]any)
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want only this host's row", len(entries))
	}
	url, _ := entries[0].(map[string]any)["url"].(string)
	if url != "https://example.com/a" {
		t.Fatalf("url = %q, want the row belonging to this token's host", url)
	}
}

func TestHistorySaysWhenThereIsNoLedger(t *testing.T) {
	// Off is not empty. Answering [] would tell the caller this site has never
	// submitted anything, which is a different and false statement.
	engine := newFakeEngine(t, 200)
	srv := newTestServer(t, engine)
	srv.ledger = nil

	recorder, body := getHistory(t, srv, "Bearer "+testToken, "")
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", recorder.Code)
	}
	if body["reason"] != reasonNoLedger {
		t.Fatalf("reason = %v, want %q", body["reason"], reasonNoLedger)
	}
}

func TestHistoryRefusesAnImpossibleLimit(t *testing.T) {
	engine := newFakeEngine(t, 200)
	srv := newTestServer(t, engine)
	srv.ledger = testLedger(t, 90*24*time.Hour)

	for _, query := range []string{"?limit=0", "?limit=501", "?limit=abc", "?since=not-a-number"} {
		recorder, _ := getHistory(t, srv, "Bearer "+testToken, query)
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400", query, recorder.Code)
		}
	}
}

func TestHistoryIsEmptyRatherThanNull(t *testing.T) {
	engine := newFakeEngine(t, 200)
	srv := newTestServer(t, engine)
	srv.ledger = testLedger(t, 90*24*time.Hour)

	_, body := getHistory(t, srv, "Bearer "+testToken, "")
	entries, ok := body["entries"].([]any)
	if !ok {
		t.Fatalf("entries = %v, want an empty array rather than null", body["entries"])
	}
	if len(entries) != 0 {
		t.Fatalf("entries = %d, want 0", len(entries))
	}
}
