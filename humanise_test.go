package main

// The words the panel prints, checked against the tables in docs/UI.md.
//
// These are the only tests that can say what a row reads, because the templates
// only place the strings: whether a row said "0" or "pending" was a decision made
// in humanise.go, and this is where the decision is pinned. Every test here is
// named for the behaviour, because the failure message is the only documentation
// a later change will get.

import (
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func TestStatusWordNamesTheVerdictBeforeTheReason(t *testing.T) {
	// The scan answers "is anything wrong" before the reader has read anything, so
	// the word has to be right on its own - the code says which, the clause says
	// why, and neither is allowed to be a number.
	cases := []struct {
		status int
		reason string
		want   string
	}{
		{status: http.StatusOK, reason: reasonAccepted, want: "accepted"},
		{status: http.StatusAccepted, reason: reasonAccepted, want: "accepted"},
		// The two rows that used to print a bare 0: a submission the engine never
		// answered, and a host that has never submitted at all.
		{status: 0, reason: reasonEngineError, want: "no answer"},
		{status: 0, reason: "", want: "no answer"},
		// A batch this instance refused itself never reached an engine, so it has
		// no status either - and "no answer" is the honest reading of that.
		{status: 0, reason: reasonThrottled, want: "no answer"},
		{status: http.StatusBadRequest, reason: reasonBadRequest, want: "refused"},
		{status: http.StatusUnauthorized, reason: reasonUnknownToken, want: "refused"},
		{status: http.StatusForbidden, reason: reasonKeyRejected, want: "refused"},
		{status: http.StatusUnprocessableEntity, reason: reasonHostMismatch, want: "refused"},
		{status: http.StatusTooManyRequests, reason: reasonRateLimited, want: "throttled"},
		{status: http.StatusServiceUnavailable, reason: reasonOverloaded, want: "throttled"},
		{status: http.StatusInternalServerError, reason: reasonEngineError, want: "refused"},
		{status: http.StatusTeapot, reason: reasonEngineRejected, want: "refused"},
		// Neither taken nor refused: a redirect or a 204 is not an IndexNow answer.
		{status: http.StatusMultipleChoices, reason: "", want: "no answer"},
		{status: http.StatusNoContent, reason: "", want: "no answer"},
	}

	for _, testCase := range cases {
		got := statusWord(testCase.status, testCase.reason)
		if got != testCase.want {
			t.Fatalf("statusWord(%d, %q) = %q, want %q", testCase.status, testCase.reason, got, testCase.want)
		}
		// The number belongs in the code column, if anywhere: a verdict word that
		// carried digits would be the fabricated 0 again in a different shape.
		if strings.ContainsAny(got, "0123456789") {
			t.Fatalf("statusWord(%d, %q) = %q prints a number", testCase.status, testCase.reason, got)
		}
	}
}

func TestStatusWordTreatsThrottlingAsItsOwnVerdict(t *testing.T) {
	// 429 and 503 both mean "come back later", which is the one thing an operator
	// must not confuse with "this will never work": the first needs patience, the
	// second needs a fix. That is why throttling is a verdict and not a kind of
	// refusal.
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		if got := statusWord(status, ""); got != "throttled" {
			t.Fatalf("statusWord(%d) = %q, want throttled", status, got)
		}
	}

	// The neighbours on both sides are refusals, so the two statuses are doing the
	// work rather than the range they sit in.
	for _, status := range []int{
		http.StatusBadRequest,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusInternalServerError,
		http.StatusBadGateway,
	} {
		if got := statusWord(status, ""); got != "refused" {
			t.Fatalf("statusWord(%d) = %q, want refused", status, got)
		}
	}
}

func TestKeyStateWordNeverSaysPending(t *testing.T) {
	cases := []struct {
		state keyState
		want  string
	}{
		{state: keyStateVerified, want: "verified"},
		{state: keyStateFailed, want: "failed"},
		// The pairing this word was chosen for: a check that finished without an
		// answer - the key file could not be fetched - used to print "checking",
		// which promises an answer that is not coming. The check is over and its
		// verdict is "inconclusive", and "unverified" is exactly that.
		{state: keyStatePending, want: "unverified"},
	}

	for _, testCase := range cases {
		got := keyStateWord(testCase.state)
		if got != testCase.want {
			t.Fatalf("keyStateWord(%q) = %q, want %q", testCase.state, got, testCase.want)
		}
		// "pending" is what the ledger stores and what the panel must never print:
		// an internal word is not a fact about the site, and printing it made the
		// least actionable word on the page the loudest.
		if strings.Contains(strings.ToLower(got), "pending") {
			t.Fatalf("keyStateWord(%q) = %q still says pending", testCase.state, got)
		}
	}

	// A state this build does not know falls back to the same word, and that is a
	// decision rather than an accident of the default branch: a key nobody has proven
	// either way has not been shown to be good or bad, so the panel says the one
	// thing that is true of it. Passing the stored value through would put an
	// internal word on the page, which is the bug this function exists to prevent.
	for _, unknown := range []keyState{"", "unheard-of"} {
		if got := keyStateWord(unknown); got != "unverified" {
			t.Fatalf("keyStateWord(%q) = %q, want unverified for a state this build does not know", unknown, got)
		}
	}

	// And no state says "checking" at all. It was the old word, and it is false on a
	// row that will never resolve while being only accidentally true on one that is
	// in flight - so a word that promises progress has no row to live on.
	for _, state := range []keyState{keyStatePending, keyStateVerified, keyStateFailed, ""} {
		if got := keyStateWord(state); got == "checking" {
			t.Fatalf("keyStateWord(%q) = %q, which promises an answer that may never come", state, got)
		}
	}
}

func TestEngineClauseDoesNotRepeatTheVerdict(t *testing.T) {
	// The word above the clause is "no answer" for a status of zero, so every
	// clause would be the same fact twice - reasonEngineError's "engine did not
	// answer" was exactly that. The clause adds what the word does not say or it
	// says nothing at all.
	for _, testCase := range reasonClauseCases() {
		if got := engineClause(testCase.value, 0); got != "" {
			t.Fatalf("engineClause(%q, 0) = %q, want no clause under a verdict of no answer", testCase.value, got)
		}
	}

	// Nothing at all is also a status of zero: a host that has never submitted.
	if got := engineClause("", 0); got != "" {
		t.Fatalf("engineClause(\"\", 0) = %q, want nothing", got)
	}

	// The engine's own words outlive the verdict. They are the useful half of a
	// failure, and they are reachable without the clause repeating "no answer".
	detail := submissionResult{Reason: reasonEngineError, Detail: "dial tcp: connection refused"}
	if got := engineDetailHuman(detail); got != "dial tcp: connection refused" {
		t.Fatalf("engineDetailHuman = %q, want the engine's own sentence alone", got)
	}

	// A status the engine really sent keeps its clause: 429 says who is throttling,
	// which the word "throttled" on its own cannot know.
	if got := engineClause(reasonRateLimited, http.StatusTooManyRequests); got == "" {
		t.Fatal("engineClause(reasonRateLimited, 429) is empty, but that row has a reason the word does not say")
	}

	// And 202 keeps its clause for the same kind of reason: "accepted" is true and
	// incomplete, because IndexNow has not fetched the key yet.
	if got := engineClause(reasonAccepted, http.StatusAccepted); got != "awaiting key check" {
		t.Fatalf("engineClause(reasonAccepted, 202) = %q, want awaiting key check", got)
	}
}

// reasonClauseCase is one reason constant, the status a row carrying it reports,
// and the clause that row shows.
//
// status is the one this instance answers a caller with for that reason
// (httpStatusFor), not a status the engine chose: for the local refusals there is
// no engine status at all. Zero is in no case on purpose - what a status of zero
// returns is pinned by TestEngineClauseDoesNotRepeatTheVerdict.
type reasonClauseCase struct {
	name   string
	value  string
	status int
	want   string
}

func reasonClauseCases() []reasonClauseCase {
	return []reasonClauseCase{
		// 202, not 200: the accepted batch is the one case where the clause is
		// what the word leaves undone.
		{name: "reasonAccepted", value: reasonAccepted, status: http.StatusAccepted, want: "awaiting key check"},
		{name: "reasonBadRequest", value: reasonBadRequest, status: http.StatusBadRequest, want: "request was not usable"},
		{name: "reasonInvalidURL", value: reasonInvalidURL, status: http.StatusBadRequest, want: "not an absolute url"},
		{name: "reasonTooMany", value: reasonTooMany, status: http.StatusBadRequest, want: "too many urls in one request"},
		{name: "reasonNonDefaultPort", value: reasonNonDefaultPort, status: http.StatusBadRequest, want: "port is not forwarded"},
		{name: "reasonKeyRejected", value: reasonKeyRejected, status: http.StatusForbidden, want: "key file refused"},
		{name: "reasonHostMismatch", value: reasonHostMismatch, status: http.StatusUnprocessableEntity, want: "host does not match the key"},
		{name: "reasonOutOfKeyScope", value: reasonOutOfKeyScope, status: http.StatusBadRequest, want: "outside the key's directory"},
		{name: "reasonRateLimited", value: reasonRateLimited, status: http.StatusTooManyRequests, want: "engine is throttling this address"},
		// engine_rejected is the bucket for a status with no rule of its own, so any
		// 4xx outside 400/403/422/429 is a status this reason can actually carry.
		{name: "reasonEngineRejected", value: reasonEngineRejected, status: http.StatusConflict, want: "engine refused it"},
		{name: "reasonEngineError", value: reasonEngineError, status: http.StatusBadGateway, want: "engine did not answer"},
		{name: "reasonPayloadTooLarge", value: reasonPayloadTooLarge, status: http.StatusRequestEntityTooLarge, want: "body was too large"},
		{name: "reasonUnknownToken", value: reasonUnknownToken, status: http.StatusUnauthorized, want: "token not recognised"},
		{name: "reasonNoLedger", value: reasonNoLedger, status: http.StatusServiceUnavailable, want: "no history recorded"},
		{name: "reasonMethodNotAllowed", value: reasonMethodNotAllowed, status: http.StatusMethodNotAllowed, want: "method not allowed"},
		{name: "reasonThrottled", value: reasonThrottled, status: http.StatusTooManyRequests, want: "this instance is limiting this site"},
		{name: "reasonOverloaded", value: reasonOverloaded, status: http.StatusServiceUnavailable, want: "no engine slot available"},
	}
}

func TestEveryReasonConstantHasAClause(t *testing.T) {
	cases := reasonClauseCases()

	for _, testCase := range cases {
		got := engineClause(testCase.value, testCase.status)
		if strings.HasPrefix(got, "unmapped reason:") {
			t.Fatalf("%s (%q) has no clause: %q - add one to engineClause", testCase.name, testCase.value, got)
		}
		if got != testCase.want {
			t.Fatalf("engineClause(%q, %d) = %q, want %q", testCase.value, testCase.status, got, testCase.want)
		}
		// Lowercase throughout, because the stylesheet uppercases the verdict word
		// and nothing else. A clause that shouted on its own would be a second
		// thing competing with the scan.
		if got != strings.ToLower(got) {
			t.Fatalf("engineClause(%q) = %q is not lowercase sentence case", testCase.value, got)
		}
	}

	// A reason this build does not know is still named, not described: the code is
	// what the API and the log use, so it stays searchable. A sentence invented for
	// it would be a guess dressed as an answer.
	if got := engineClause("teapot", http.StatusTeapot); got != "unmapped reason: teapot" {
		t.Fatalf("engineClause(\"teapot\") = %q, want the code named", got)
	}

	// The table above only keeps the vocabulary closed if it cannot silently fall
	// behind the constants themselves. Every reason this package declares has to
	// appear in it, and every entry has to still be declared, so adding a reason
	// fails here until it has been given words.
	declared := make(map[string]string, len(cases))
	all := reasonConstantsInSource(t)
	for name, value := range all {
		if _, exempt := reasonExempt[name]; exempt {
			continue
		}
		declared[name] = value
	}

	covered := make(map[string]string, len(cases))
	for _, testCase := range cases {
		covered[testCase.name] = testCase.value
	}

	for _, name := range sortedKeys(declared) {
		value, ok := covered[name]
		if !ok {
			t.Fatalf("%s = %q is declared but has no clause case; add it to reasonClauseCases", name, declared[name])
		}
		if value != declared[name] {
			t.Fatalf("%s is %q in the source and %q in reasonClauseCases", name, declared[name], value)
		}
	}

	for _, name := range sortedKeys(covered) {
		if _, ok := declared[name]; !ok {
			t.Fatalf("%s is in reasonClauseCases but is no longer declared; remove the case", name)
		}
	}

	// An exemption left behind by a constant that no longer exists is a comment
	// lying about the code, so it fails here as well.
	for _, name := range sortedKeys(reasonExempt) {
		if _, ok := all[name]; !ok {
			t.Fatalf("%s is exempt from this test but no longer declared; drop the exemption", name)
		}
	}
}

// reasonExempt are lowercase reason-prefixed constants that are not reasons a row
// can carry. Each entry needs a comment saying why, so that an exemption is a
// decision written down rather than a name someone forgot.
var reasonExempt = map[string]string{
	// reasonLabelAccepted is a /metrics label value, not a ledger reason: it names
	// the accepted outcome for Prometheus, and no row stores it.
	"reasonLabelAccepted": "a /metrics label value, not a reason any row carries",
}

// reasonConstantsInSource reads every reason-prefixed constant declaration in the
// package, exemptions included, so a reason added anywhere is noticed by the test
// above rather than by an operator reading "unmapped reason: something_new" in the
// panel.
func reasonConstantsInSource(t *testing.T) map[string]string {
	t.Helper()

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read the package directory: %v", err)
	}

	// Both declaration shapes count: a constant inside a grouped const block, and
	// one declared on its own with const in front of it.
	declaration := regexp.MustCompile(`(?m)^(?:[ \t]*const[ \t]+)?[ \t]*(reason[A-Za-z]+)[ \t]*=[ \t]*"([^"]*)"`)

	found := make(map[string]string)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}

		source, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}

		for _, match := range declaration.FindAllStringSubmatch(string(source), -1) {
			found[match[1]] = match[2]
		}
	}

	if len(found) == 0 {
		t.Fatal("no reason constants matched; the declarations or this pattern have moved")
	}

	return found
}

func sortedKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	return keys
}
