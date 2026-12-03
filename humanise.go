package main

// Turning what the engine said into something a person can read.
//
// The panel used to print the engine's raw body into a table cell, which is the
// single worst thing a diagnostic console can do: the operator is looking for
// "did this work and if not why", and a JSON blob answers neither in the time it
// takes to scan a row. So every refusal becomes one clause of at most about six
// words, and the payload stays available behind <details> for the case where the
// clause is not enough.
//
// The vocabulary here is deliberately small and closed, like the reason
// vocabulary it sits on top of. A clause nobody can map is a bug in this file, not
// an excuse to fall back to JSON — the fallback names the code instead.

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

// statusWord is the verdict a row shows first: the scan is the word, the code is
// the diagnosis, the clause is the reason.
//
// There are four words because a scan reads shapes, not sentences, and because
// four outcomes need four different responses from the operator: the batch was
// taken, the engine told us to come back later, the engine said no, or nothing
// came back at all. Throttling is its own word and not a kind of refusal - "retry
// in a minute" and "this will never work" are the two most different answers a
// panel can give, and 429 and 503 both say the first.
//
// The reason decides whether the batch was accepted, and the status only decides
// which non-accepted word it gets. That is not a preference: every count in the
// panel - the readouts, the chart's two segments, the failed/healthy split - is
// built on the ledger's own test, "a row is accepted when its reason is empty". If
// the word were chosen by status alone, a 301 that carried reasonEngineRejected
// would read "no answer" above the clause "engine refused it" while the readout
// counted it refused: three opinions about one row. So a non-empty reason that is
// not throttling is a refusal, whatever the number says.
//
// A status of zero is the exception, and it comes first: nothing came back at all,
// so there is no verdict to have been refused. "no answer" is the honest word and
// the panel never prints the 0 itself, because a fabricated code is worse than a
// missing one. Throttling keeps its own word because "retry in a minute" and "this
// will never work" are the two most different answers a panel can give - and a 429
// that carried a reason is still throttling, not a refusal.
//
// The reason is tested before the success codes, and that order is the whole point.
// A row is accepted exactly when its reason is empty - that is the test the readouts
// count with - so a 200 that somehow carries a reason is printed as refused rather
// than as accepted. The ledger only writes that combination from a hand-edited or
// older-schema row, and a word that agrees with the count and the row's own edge is
// worth more than one that trusts the number.
func statusWord(status int, reason string) string {
	switch {
	case status == 0:
		// Not a status the engine sent: nothing was asked, or nothing landed.
		return "no answer"
	case status == http.StatusTooManyRequests, status == http.StatusServiceUnavailable:
		return "throttled"
	case reason != "":
		// The ledger's own record that the engine did not take this batch. A 3xx, an odd
		// 2xx, or a 200 carrying a reason lands here, which is what keeps the word and
		// the counts from disagreeing.
		return "refused"
	case status == http.StatusOK, status == http.StatusAccepted:
		return "accepted"
	case status >= 400:
		return "refused"
	}

	// A 1xx, 3xx or 2xx that is not 200 or 202 and carried no reason: a status this
	// table does not cover, with nothing recorded to say what it meant. "no answer"
	// is the only word that is not a guess.
	return "no answer"
}

// keyStateWord is the panel's word for a key state. The ledger says "pending"
// because that is what the check is; the panel says "unverified" because that is
// what is known about the site, which is nothing either way.
//
// "checking" was the obvious word and it was a lie. It promises an answer that is
// still coming, and most of the states behind keyStatePending are not that: the
// origin was unreachable, the request timed out, the check was cut short, the
// engine answered 202 and never came back. A row reading "checking" above "could
// not be fetched" describes a future that is not going to arrive. "unverified" is
// true of both cases - a check in flight, and a check that returned nothing - and
// it promises nothing, which is the only thing this function may do: name what is
// known without implying progress the instance cannot guarantee.
//
// The fallback is the same word rather than the stored value: a state this build
// does not know is a state it cannot describe, so the panel says the only thing
// that is true of a key nobody has proven either way. Passing the stored value
// through would put an internal word on the page - "pending" reads as work in
// progress to the ledger and as nothing at all to an operator - which is the bug
// this function exists to prevent.
func keyStateWord(state keyState) string {
	switch state {
	case keyStateVerified:
		return "verified"
	case keyStateFailed:
		return "failed"
	}

	return "unverified"
}

// engineClause explains a submission's outcome in one clause.
//
// It is given the reason and the engine's status because either alone is
// ambiguous: reasonKeyRejected with 403 is the engine refusing our key file, while
// reasonRateLimited with 429 is the engine refusing our frequency, and reason is
// empty for an accepted batch with 200 or 202.
func engineClause(reason string, engineStatus int) string {
	// A status of zero is not a verdict: the engine was never asked, or the request
	// never landed. The word above the clause already says "no answer", so a clause
	// here can only say it a second time - reasonEngineError's "engine did not
	// answer" did exactly that, and printed the same fact twice in one cell. What
	// actually happened is kept in the result's own detail, which the panel puts
	// behind <details>.
	//
	// Nothing the panel prints is lost to this: a batch this instance refused itself
	// carries no engine status, and the ledger only records rows an engine answered
	// (see the EngineStatus test before ledger.record), so no ledger row ever reaches
	// this line with a 0. A locally refused result keeps its explanation in its own
	// Detail, which engineDetailHuman prints for exactly that case; the clauses below
	// stay mapped because the vocabulary is a property of the reason list, and a
	// reason with no words is one this file has forgotten.
	if engineStatus == 0 {
		return ""
	}

	switch reason {
	case reasonAccepted:
		if engineStatus == http.StatusAccepted {
			// 202 is the one status that does not mean "done": IndexNow has taken
			// the notification and has not yet fetched the key. Saying "accepted"
			// for both would hide the difference between done and pending.
			return "awaiting key check"
		}
		return ""
	case reasonKeyRejected:
		return "key file refused"
	case reasonHostMismatch:
		return "host does not match the key"
	case reasonOutOfKeyScope:
		return "outside the key's directory"
	case reasonRateLimited:
		// "address", not "ip": docs/UI.md prints this row as "the engine is
		// throttling this address", and the panel speaks the plainer word - the
		// operator reading it is not necessarily the person who wrote the config.
		return "engine is throttling this address"
	case reasonEngineRejected:
		return "engine refused it"
	case reasonEngineError:
		return "engine did not answer"
	case reasonInvalidURL:
		return "not an absolute url"
	case reasonTooMany:
		return "too many urls in one request"
	case reasonNonDefaultPort:
		return "port is not forwarded"
	case reasonBadRequest:
		return "request was not usable"
	case reasonThrottled:
		return "this instance is limiting this site"
	case reasonOverloaded:
		return "no engine slot available"
	case reasonPayloadTooLarge:
		return "body was too large"
	case reasonMethodNotAllowed:
		return "method not allowed"
	case reasonUnknownToken:
		return "token not recognised"
	case reasonNoLedger:
		return "no history recorded"
	}

	// An unmapped reason is named rather than described. The word is what the API
	// and the log use, so it is still searchable; inventing a sentence for a
	// reason this build does not know would be a guess dressed as an answer.
	if reason != "" {
		return "unmapped reason: " + reason
	}

	return ""
}

// engineDetailHuman is the sentence shown under a status: the clause, and the
// engine's own words when it gave any.
//
// The engine's message is the most useful thing in a refusal, but it is written
// for a developer and can be a paragraph. It is reduced to its first sentence and
// capped, because this line sits in a table cell whose height must not depend on
// what a third party chose to send.
func engineDetailHuman(result submissionResult) string {
	clause := engineClause(result.Reason, result.EngineStatus)

	sentence := firstSentence(result.Detail)
	if sentence == "" {
		return clause
	}
	if clause == "" {
		return sentence
	}

	return clause + ": " + sentence
}

// firstSentence returns the first sentence of a detail string, capped, with
// whitespace collapsed. It is the cheapest useful summary of a body this process
// never asked to be long.
func firstSentence(detail string) string {
	collapsed := strings.Join(strings.Fields(detail), " ")
	if collapsed == "" {
		return ""
	}

	// A JSON body is what the engine actually sends; its "message" field is the
	// part written for a human. Pull that out when it is there.
	if message := jsonMessage(collapsed); message != "" {
		collapsed = message
	}

	if end := strings.IndexAny(collapsed, ".!?"); end > 0 {
		collapsed = collapsed[:end]
	}

	const cap = 90
	if len(collapsed) > cap {
		// Cut at a word boundary where one is close to the cap, so the sentence
		// does not end mid-word.
		cut := strings.LastIndex(collapsed[:cap], " ")
		if cut < cap/2 {
			cut = cap
		}
		collapsed = strings.TrimRight(collapsed[:cut], " ,;:") + "…"
	}

	return collapsed
}

// jsonMessage pulls the human-written message out of an engine error body.
//
// It is a hand-rolled scan rather than a decode, on purpose: this runs on a string
// that has already been truncated to the engine detail cap, so it may be invalid
// JSON, and a decode failure must not cost the operator the whole line.
func jsonMessage(body string) string {
	const key = `"message":`
	at := strings.Index(body, key)
	if at < 0 {
		return ""
	}

	rest := strings.TrimSpace(body[at+len(key):])
	if !strings.HasPrefix(rest, `"`) {
		return ""
	}
	rest = rest[1:]

	// Up to the closing quote, honouring escaped quotes.
	var out strings.Builder
	for i := 0; i < len(rest); i++ {
		switch {
		case rest[i] == '\\' && i+1 < len(rest):
			i++
			out.WriteByte(rest[i])
		case rest[i] == '"':
			return out.String()
		default:
			out.WriteByte(rest[i])
		}
	}

	return ""
}

// ageForHumans renders a timestamp the way an operator says it out loud.
//
// It never returns a date, at any age. The panel shows one form for one fact - "3w
// ago" in a readout, in a table cell and in the rail - because the same timestamp
// written two ways on two screens reads as two facts, and because a date at readout
// size is wide enough to wrap a 26px value inside a half-width cell at 390px. The
// exact value is never lost: every caller puts the absolute in the element's title,
// and the tables put it in the datetime attribute as well.
//
// The units stop at years rather than falling back to a date once "ago" stops being
// useful - the reason the fallback existed is that "412d ago" is unreadable, and
// "1y ago" is the short form of the same fact.
func ageForHumans(at, now time.Time) string {
	if at.IsZero() {
		return "never"
	}

	delta := now.Sub(at)
	if delta < 0 {
		// A clock that went backwards, or a row written a moment in the future by a
		// process whose clock is ahead. "just now" is the honest reading.
		return "just now"
	}

	switch {
	case delta < time.Minute:
		return "just now"
	case delta < time.Hour:
		return fmt.Sprintf("%dm ago", int(delta.Minutes()))
	case delta < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(delta.Hours()))
	case delta < 7*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(delta.Hours()/24))
	case delta < 28*24*time.Hour:
		return fmt.Sprintf("%dw ago", int(delta.Hours()/(24*7)))
	case delta < 365*24*time.Hour:
		// Months are counted in thirties because that is what the word means to a
		// reader; the floor keeps the first month from reading "0mo".
		months := int(delta.Hours() / (24 * 30))
		if months < 1 {
			months = 1
		}
		return fmt.Sprintf("%dmo ago", months)
	}

	years := int(delta.Hours() / (24 * 365))
	if years < 1 {
		years = 1
	}

	return fmt.Sprintf("%dy ago", years)
}

// keyClause turns the error a key-file check stored into one clause.
//
// The stored detail is a Go error chain - "key file unreachable: fetch key file:
// Get \"https://…\": EOF" - which is precise and unreadable. In a table cell it
// gets truncated mid-URL, so the one thing a reader needs (was it unreachable, or
// present but wrong?) is the one thing that gets cut.
func keyClause(detail string) string {
	lower := strings.ToLower(detail)

	switch {
	case detail == "":
		return ""
	case strings.Contains(lower, "unreachable"):
		return "could not be fetched"
	case strings.Contains(lower, "does not match"):
		return "file holds something else"
	case strings.Contains(lower, "returned 404"):
		return "file is missing (404)"
	case strings.Contains(lower, "returned 403"):
		return "fetch was refused (403)"
	case strings.Contains(lower, "returned"):
		// "returned 500", "returned 301" - the number is the useful part.
		return firstSentence(detail)
	case strings.Contains(lower, "canceled"), strings.Contains(lower, "deadline"):
		return "check did not finish"
	}

	return firstSentence(detail)
}
