package main

// payment.stripe.cancel (ut-docs reference/payment-provider-contract.md,
// section A: ".cancel is ADR-0201's abort"). The cashier's Cancel, New sale, or
// Pay again after a lost cancel. It only asks: the running authorize, or a later
// .status, gives the verdict. Rules:
//   - It never cancels another payment: only the PaymentIntent on record for this
//     request id, and the reader's action only while the reader shows that very
//     PaymentIntent (GET /v1/terminal/readers/{id}, action.process_payment_intent).
//   - The same request id may come more than once, also when nothing is open:
//     that is not an error.
//   - It is written down first (key "cancels", last 8), because the authorize
//     may not have stored its payment yet. The mark names the try: the request id
//     and its attempt counter Seq, which is also in the Idempotency-Key. That try
//     never puts its payment on the reader, and stops it if it is there. A try that
//     ended for certain moves Seq on, so the next Pay is not touched.
//   - It carries the time it came (At). Pay again first settles the payment the
//     earlier try left open, which moves Seq on; a cancel pressed then is written
//     for the old try. The new try also obeys a mark of the try before it that
//     came after this authorize started: only the running authorize can be
//     cancelled then. A cancel core sends before Pay again (contract section A,
//     case 3) is older than the authorize, so it never stops the new try.
//   - It cancels the PaymentIntent only while it still waits for a card
//     (requires_payment_method, requires_confirmation, requires_action): a cancel
//     on requires_capture would release an approved hold.

import (
	"encoding/json"
	"time"
)

const (
	cancelsKey = "cancels"
	maxCancels = 8
)

type cancelEntry struct {
	ID  string `json:"id"`
	Seq int    `json:"seq"`          // the try (attemptEntry.Seq)
	At  int64  `json:"at,omitempty"` // when it came, Unix nanoseconds
}

func loadCancels(kv kvStore) []cancelEntry {
	var list []cancelEntry
	_ = json.Unmarshal([]byte(kv.get(cancelsKey)), &list)
	return list
}

// noteCancel writes down that try seq of request id was asked to stop at time at.
func noteCancel(kv kvStore, id string, seq int, at time.Time) error {
	list := make([]cancelEntry, 0, maxCancels)
	for _, e := range loadCancels(kv) {
		if e.ID != id {
			list = append(list, e)
		}
	}
	list = append(list, cancelEntry{ID: id, Seq: seq, At: at.UnixNano()})
	if len(list) > maxCancels {
		list = list[len(list)-maxCancels:]
	}
	b, _ := json.Marshal(list)
	return kv.put(cancelsKey, b)
}

// cancelAsked: try seq of request id was asked to stop.
func cancelAsked(kv kvStore, id string, seq int) bool {
	if id == "" {
		return false
	}
	for _, e := range loadCancels(kv) {
		if e.ID == id && e.Seq == seq {
			return true
		}
	}
	return false
}

// cancelForRun: the authorize that started at start runs try seq of request id
// and was asked to stop, also while it was still settling the try before.
func cancelForRun(kv kvStore, id string, seq int, start time.Time) bool {
	if cancelAsked(kv, id, seq) {
		return true
	}
	if id == "" || seq < 1 {
		return false
	}
	for _, e := range loadCancels(kv) {
		if e.ID == id && e.Seq == seq-1 && e.At > start.UnixNano() {
			return true
		}
	}
	return false
}

// cancelAnswer handles one cancel. api is nil when there is no usable
// credential: then it is only written down. now is when it came.
func cancelAnswer(api stripeAPI, kv kvStore, p eventPayload, now time.Time) []byte {
	id := p.AuthorizeRequestID
	if !searchableID.MatchString(id) {
		return hookFail("invalid_request_id", nil)
	}
	list, err := readAttempts(kv)
	if err != nil {
		logf("stripe: cancel: the attempt record cannot be read (%v)", err)
		return hookFail("record_unreadable", nil)
	}
	var rec attemptEntry
	for _, e := range list {
		if e.ID == id {
			rec = e
		}
	}
	werr := noteCancel(kv, id, rec.Seq, now)
	if werr != nil {
		logf("stripe: cancel: could not write it down (%v)", werr)
	}
	if !rec.open() || !validPIRef(rec.Ref) || api == nil {
		if werr != nil {
			return hookFail("cancel_not_recorded", nil)
		}
		return hookOK(nil)
	}
	if validReaderID(rec.Reader) {
		body, status, ok := api.call("GET", "/v1/terminal/readers/"+rec.Reader, "", "")
		if ok && status == 200 && readerShows(body, rec.Ref) {
			api.call("POST", "/v1/terminal/readers/"+rec.Reader+"/cancel_action", "", "")
		}
	}
	if !waitsForCard(api, rec.Ref) {
		logf("stripe: cancel: %s does not wait for a card, left as it is", maskRef(rec.Ref))
		return hookOK(nil)
	}
	api.call("POST", "/v1/payment_intents/"+rec.Ref+"/cancel", "", "")
	logf("stripe: cancel asked for %s", maskRef(rec.Ref))
	return hookOK(nil)
}

// waitsForCard: Stripe shows pi waiting for a payment method or confirmation.
// Anything else (held, paid, processing, cancelled, unreadable) is left alone.
func waitsForCard(api stripeAPI, pi string) bool {
	body, status, ok := api.call("GET", "/v1/payment_intents/"+pi, "", "")
	var p struct {
		Status string `json:"status"`
	}
	if !ok || status != 200 || json.Unmarshal(body, &p) != nil {
		return false
	}
	switch p.Status {
	case "requires_payment_method", "requires_confirmation", "requires_action":
		return true
	}
	return false
}

// answerOK reads the "ok" of a hook answer.
func answerOK(b []byte) bool {
	var a struct {
		OK bool `json:"ok"`
	}
	return json.Unmarshal(b, &a) == nil && a.OK
}

// readerShows: the reader's current action is processing PaymentIntent pi.
func readerShows(body []byte, pi string) bool {
	var r struct {
		Action *struct {
			Type    string `json:"type"`
			Process *struct {
				PI string `json:"payment_intent"`
			} `json:"process_payment_intent"`
		} `json:"action"`
	}
	return json.Unmarshal(body, &r) == nil && r.Action != nil && r.Action.Type == "process_payment_intent" &&
		r.Action.Process != nil && r.Action.Process.PI == pi
}
