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
//     may not have stored its payment yet. An authorize that started before the
//     cancel then never puts its payment on the reader, and stops it if it is
//     there. One that starts later is a new try and ignores it.

import (
	"encoding/json"
	"time"
)

const (
	cancelsKey = "cancels"
	maxCancels = 8
)

type cancelEntry struct {
	ID string `json:"id"`
	At int64  `json:"at"` // unix seconds
}

func loadCancels(kv kvStore) []cancelEntry {
	var list []cancelEntry
	_ = json.Unmarshal([]byte(kv.get(cancelsKey)), &list)
	return list
}

// noteCancel writes down that request id was asked to stop at now.
func noteCancel(kv kvStore, id string, now time.Time) error {
	list := make([]cancelEntry, 0, maxCancels)
	for _, e := range loadCancels(kv) {
		if e.ID != id {
			list = append(list, e)
		}
	}
	list = append(list, cancelEntry{ID: id, At: now.Unix()})
	if len(list) > maxCancels {
		list = list[len(list)-maxCancels:]
	}
	b, _ := json.Marshal(list)
	return kv.put(cancelsKey, b)
}

// cancelAsked: request id was asked to stop at or after since.
func cancelAsked(kv kvStore, id string, since time.Time) bool {
	if id == "" {
		return false
	}
	for _, e := range loadCancels(kv) {
		if e.ID == id && e.At >= since.Unix() {
			return true
		}
	}
	return false
}

// cancelAnswer handles one cancel. api is nil when there is no usable
// credential: then it is only written down.
func cancelAnswer(api stripeAPI, kv kvStore, now time.Time, p eventPayload) []byte {
	id := p.AuthorizeRequestID
	if !searchableID.MatchString(id) {
		return hookFail("invalid_request_id", nil)
	}
	werr := noteCancel(kv, id, now)
	if werr != nil {
		logf("stripe: cancel: could not write it down (%v)", werr)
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
	api.call("POST", "/v1/payment_intents/"+rec.Ref+"/cancel", "", "")
	logf("stripe: cancel asked for %s", maskRef(rec.Ref))
	return hookOK(nil)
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
