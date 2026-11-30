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

// engineClause explains a submission's outcome in one clause.
//
// It is given the reason and the engine's status because either alone is
// ambiguous: reasonKeyRejected with 403 is the engine refusing our key file, while
// reasonRateLimited with 429 is the engine refusing our frequency, and reason is
// empty for an accepted batch with 200 or 202.
func engineClause(reason string, engineStatus int) string {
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
		return "engine is throttling this ip"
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

// ageForHumans renders a timestamp the way an operator says it out loud, and
// falls back to the date once "ago" stops being useful.
//
// The exact value is never lost: the template puts it in the title and the
// datetime attribute of the same element.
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
	}

	return at.UTC().Format("2006-01-02")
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
