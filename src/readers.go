package main

// Per-call reader (ut-docs#6566). The till's reader registry may name the
// Stripe Terminal reader for one authorize call (`reader_id` in the payload),
// and may ask for the state of several readers (`payment.stripe.readers`).
// Untagged so `go test` covers it; main.go only wires the host.
//
// Security: the reader id is put into a Stripe URL path, so a payload id is
// format-checked first (an id such as `tmr_1/../x` must never reach a URL).

import (
	"encoding/json"
	"net/url"
	"strings"
)

const declineInvalidReader = "invalid_reader"

// maxStateReaders caps one state call: the check is sequential HTTP inside one
// guest call, and the host gate is short.
const maxStateReaders = 16

// validReaderID is Stripe Terminal's `tmr_` plus 1..64 letters or digits.
func validReaderID(id string) bool {
	if !strings.HasPrefix(id, "tmr_") {
		return false
	}
	rest := id[len("tmr_"):]
	if len(rest) < 1 || len(rest) > 64 {
		return false
	}
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return true
}

// chooseReader picks the reader for an authorize call. A payload id wins; a
// missing or empty one falls back to the `stripe_reader_id` setting exactly as
// before (an old till never sends it). A payload id that is present but
// malformed declines with invalid_reader: never a fallback to another reader,
// which would charge a different physical device.
func chooseReader(payloadID, settingID string) (id, reason string) {
	if strings.TrimSpace(payloadID) == "" {
		return strings.TrimSpace(settingID), ""
	}
	if !validReaderID(payloadID) { // strict: no trimming of a non-empty id
		return "", declineInvalidReader
	}
	return payloadID, ""
}

type readerState struct {
	ReaderID string `json:"reader_id"`
	State    string `json:"state"` // ready | busy | offline | unknown
	Reason   string `json:"reason,omitempty"`
}

// readerStates asks Stripe for each reader's state (read-only GET). A ref that
// is not a valid reader id is never sent. Anything unclear is "unknown": the
// till then still lets the cashier choose, and Stripe fails safe on the charge.
func readerStates(api stripeAPI, refs []string) []readerState {
	if len(refs) > maxStateReaders {
		refs = refs[:maxStateReaders]
	}
	out := make([]readerState, 0, len(refs))
	for _, ref := range refs {
		if !validReaderID(ref) {
			out = append(out, readerState{ReaderID: ref, State: "unknown", Reason: declineInvalidReader})
			continue
		}
		out = append(out, oneReaderState(api, ref))
	}
	return out
}

func oneReaderState(api stripeAPI, ref string) readerState {
	rs := readerState{ReaderID: ref, State: "unknown"}
	body, status, ok := api.call("GET", "/v1/terminal/readers/"+url.PathEscape(ref), "", "")
	if !ok {
		logf("stripe: reader %s state: network error", maskRef(ref))
		return rs
	}
	switch status {
	case 404:
		rs.State, rs.Reason = "offline", "reader_unreachable"
		return rs
	case 401:
		rs.Reason = declineInvalidKey // never log Stripe's message: it echoes the key
		return rs
	case 200:
	default:
		return rs
	}
	var r struct {
		Status string `json:"status"`
		Action *struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"action"`
	}
	if json.Unmarshal(body, &r) != nil {
		return rs
	}
	// Stripe keeps the LAST action on the reader object after it finished
	// (status succeeded / failed) until the next action replaces it. Only an
	// in_progress action is a payment still on the reader: a finished one made
	// every reader "busy" after its first payment. An action with no readable
	// status is treated as in progress (fail safe: the cashier may still pick).
	// A cart on display stays in_progress while it shows and is no payment.
	hasAction := r.Action != nil && r.Action.Type != actionDisplay && (r.Action.Status == "" || r.Action.Status == "in_progress")
	switch r.Status {
	case "offline":
		rs.State = "offline"
	case "online":
		if hasAction {
			rs.State = "busy"
		} else {
			rs.State = "ready"
		}
	}
	return rs
}

// readersAnswer is the stdout JSON of the payment.stripe.readers hook. Only
// op "state" is served; anything else answers an empty list.
func readersAnswer(api stripeAPI, p eventPayload) []byte {
	return readersAnswerMode(api, p, p.HostMode)
}

// readersAnswerFor resolves the credential (host-supplied or the setting) and
// answers; mk builds the Stripe client for that key. An unusable credential
// answers like a missing key: every reader unknown / list error, no call.
func readersAnswerFor(p eventPayload, settingKey string, mk func(sk string) stripeAPI) []byte {
	sk, mode, reason := resolveKey(p, settingKey)
	if reason == "" && sk == "" {
		reason = "no_secret_key"
	}
	if reason != "" {
		rows := []readerState{}
		if p.Op == "state" {
			for i, r := range p.Readers {
				if i >= maxStateReaders {
					break
				}
				rows = append(rows, readerState{ReaderID: r, State: "unknown", Reason: reason})
			}
		}
		resp := map[string]any{"readers": rows}
		if p.Op == "list" {
			resp["readers"] = []listedReader{}
			resp["error"] = reason
		}
		b, _ := json.Marshal(resp)
		return b
	}
	return readersAnswerMode(mk(sk), p, mode)
}

func readersAnswerMode(api stripeAPI, p eventPayload, hostMode string) []byte {
	if p.Op == "list" {
		return listAnswer(api, p.LocationID, hostMode)
	}
	rows := []readerState{}
	if p.Op == "clear" {
		// A cashier's explicit "Reader busy - Clear": stop whatever action the
		// reader shows (stale, e.g. left by a till that crashed mid-payment).
		// Only valid reader ids are sent; the answer is the fresh state.
		refs := p.Readers
		if len(refs) > maxStateReaders {
			refs = refs[:maxStateReaders]
		}
		for _, ref := range refs {
			if validReaderID(ref) {
				api.call("POST", "/v1/terminal/readers/"+url.PathEscape(ref)+"/cancel_action", "", "")
			}
		}
		rows = readerStates(api, refs)
	}
	if p.Op == "state" {
		rows = readerStates(api, p.Readers)
		for i := range rows {
			rows[i].Reason = hostKeyReason(rows[i].Reason, hostMode)
		}
	}
	b, _ := json.Marshal(map[string]any{"readers": rows})
	return b
}
