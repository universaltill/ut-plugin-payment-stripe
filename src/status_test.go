//go:build !wasip1

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"strings"
	"testing"
	"time"
)

// payment.stripe.status (ut-docs reference/payment-provider-contract.md A).

func pi(id, status string, received, tip int64, more string) string {
	return fmt.Sprintf(`{"id":%q,"status":%q,"currency":"gbp","amount":%d,"amount_received":%d,"amount_details":{"tip":{"amount":%d}},"metadata":{"ut_request_id":"att-1"}%s}`,
		id, status, max(received, 1250), received, tip, more)
}

const (
	searchPI  = "GET /v1/payment_intents/search"
	heldMeta  = `{"id":"pi_1","status":"requires_capture","currency":"gbp","amount":5000,"amount_capturable":5000,"metadata":{"ut_request_id":"att-1","ut_hold":"1"},"latest_charge":{"created":1700000000,"payment_method_details":{"card_present":{"capture_before":1700100000}}}}`
	plainHeld = `{"id":"pi_1","status":"requires_capture","currency":"gbp","amount":5000,"amount_capturable":5000,"metadata":{"ut_request_id":"att-1"}}`
)

func askStatus(t *testing.T, api *oneStripe, kv kvStore, p eventPayload) map[string]any {
	t.Helper()
	if p.Kind == "" {
		p.Kind = "authorize"
	}
	if p.AuthorizeRequestID == "" {
		p.AuthorizeRequestID = "att-1"
	}
	before := fmt.Sprint(kv)
	ans := answerMap(t, statusAnswer(api, kv, &fakeClock{t: time.Unix(1_700_000_000, 0)}, p, "", true))
	for _, c := range api.calls {
		if !strings.HasPrefix(c, "GET ") {
			t.Errorf("not read only: %s", c)
		}
	}
	if fmt.Sprint(kv) != before {
		t.Errorf("status wrote to storage")
	}
	return ans
}

func TestStatusOfAPaymentOnRecord(t *testing.T) {
	for _, c := range []struct {
		name    string
		answer  oneAnswer
		outcome string
		tip     float64
	}{
		{"paid", oneAnswer{200, pi("pi_1", "succeeded", 1250, 0, "")}, "approved", 0},
		{"paid with a tip on the reader", oneAnswer{200, pi("pi_1", "succeeded", 1400, 150, "")}, "approved", 150},
		{"paid, amount does not match", oneAnswer{200, pi("pi_1", "succeeded", 1400, 0, "")}, "pending", 0},
		{"paid less", oneAnswer{200, pi("pi_1", "succeeded", 1000, 0, "")}, "pending", 0},
		{"paid, other currency", oneAnswer{200, strings.Replace(pi("pi_1", "succeeded", 1250, 0, ""), "gbp", "eur", 1)}, "pending", 0},
		{"cancelled", oneAnswer{200, pi("pi_1", "canceled", 0, 0, "")}, "cancelled", 0},
		{"still on the reader", oneAnswer{200, pi("pi_1", "requires_payment_method", 0, 0, `,"last_payment_error":{"code":"card_declined"}`)}, "pending", 0},
		{"processing", oneAnswer{200, pi("pi_1", "processing", 0, 0, "")}, "pending", 0},
		{"a new state", oneAnswer{200, pi("pi_1", "later", 0, 0, "")}, "pending", 0},
		{"authorised, not a hold", oneAnswer{200, plainHeld}, "pending", 0},
		{"gone", oneAnswer{404, `{"error":{"code":"resource_missing"}}`}, "pending", 0},
		{"5xx", oneAnswer{500, "{}"}, "pending", 0},
		{"401", oneAnswer{401, "{}"}, "pending", 0},
		{"429", oneAnswer{429, "{}"}, "pending", 0},
		{"not JSON", oneAnswer{200, "<html>"}, "pending", 0},
		{"no answer", oneAnswer{-1, ""}, "pending", 0},
	} {
		kv := memKV{}
		openAttempt(kv, "att-1")
		// A search would find nothing: a payment on record is never "not_found".
		api := &oneStripe{answers: map[string]oneAnswer{getPI: c.answer, searchPI: {200, `{"data":[]}`}}}
		got := askStatus(t, api, kv, eventPayload{Amount: 1250, Currency: "GBP"})
		if got["outcome"] != c.outcome {
			t.Errorf("%s: %v", c.name, got)
			continue
		}
		if c.outcome == "approved" {
			tip, _ := got["tip_amount"].(float64)
			if got["amount"] != 1250.0 || got["transaction_ref"] != "pi_1" || tip != c.tip {
				t.Errorf("%s: %v", c.name, got)
			}
		}
	}
}

// A closed attempt keeps its reference: no search, which may lag behind.
func TestStatusOfAnAttemptThatEnded(t *testing.T) {
	kv := memKV{}
	_ = putAttempt(kv, attemptEntry{ID: "att-1", Ref: "pi_1", Seq: 1, Done: true})
	api := &oneStripe{answers: map[string]oneAnswer{getPI: {200, pi("pi_1", "canceled", 0, 0, "")}, searchPI: {200, `{"data":[]}`}}}
	if got := askStatus(t, api, kv, eventPayload{Amount: 1250}); got["outcome"] != "cancelled" {
		t.Errorf("%v", got)
	}
}

func TestStatusCarriesTheCardLinesOnlyWithThePreview(t *testing.T) {
	body := pi("pi_1", "succeeded", 1250, 0, `,"latest_charge":{"payment_method_details":{"card_present":{"brand":"visa","last4":"4242","receipt":{"dedicated_file_name":"A0000000031010"}}}}`)
	for _, on := range []bool{false, true} {
		kv := memKV{}
		openAttempt(kv, "att-1")
		api := &oneStripe{answers: map[string]oneAnswer{getPI: {200, body}}}
		got := answerMap(t, statusAnswer(api, kv, &fakeClock{}, eventPayload{Kind: "authorize", AuthorizeRequestID: "att-1", Amount: 1250}, "", on))
		text, _ := got["receipt_text"].(string)
		if strings.Contains(text, "AID: A0000000031010") != on {
			t.Errorf("preview %v: %v", on, got)
		}
	}
}

func TestStatusOfAHold(t *testing.T) {
	for name, c := range map[string]struct {
		body    string
		amount  int64
		outcome string
		held    any
	}{
		"placed":           {heldMeta, 5000, "approved", true},
		"another amount":   {heldMeta, 4000, "pending", nil},
		"not a hold":       {plainHeld, 5000, "pending", nil},
		"captured at once": {`{"id":"pi_1","status":"succeeded","currency":"gbp","amount":5000,"amount_received":5000,"metadata":{"ut_hold":"1"}}`, 5000, "approved", nil},
	} {
		kv := memKV{}
		openAttempt(kv, "att-1")
		got := askStatus(t, &oneStripe{answers: map[string]oneAnswer{getPI: {200, c.body}}}, kv, eventPayload{Amount: c.amount, Currency: "GBP"})
		if got["outcome"] != c.outcome || got["held"] != c.held {
			t.Errorf("%s: %v", name, got)
		}
		if c.held == true && got["expires_at"] != "2023-11-16T02:00:00Z" {
			t.Errorf("%s: expires_at %v", name, got["expires_at"])
		}
	}
}

// Nothing on record (more than eight payments ago, or a till set up anew):
// Stripe is searched by the request id the payment carries.
func TestStatusFindsAPaymentThatIsNotOnRecord(t *testing.T) {
	hit := func(id, req string) string { return fmt.Sprintf(`{"id":%q,"metadata":{"ut_request_id":%q}}`, id, req) }
	paid, gone, open := pi("pi_1", "succeeded", 1250, 0, ""), pi("pi_2", "canceled", 0, 0, ""), pi("pi_2", "requires_payment_method", 0, 0, "")
	for _, c := range []struct {
		name    string
		search  oneAnswer
		second  string
		id, ref string
		outcome string
	}{
		{"one", oneAnswer{200, `{"data":[` + hit("pi_1", "att-1") + `]}`}, "", "", "", "approved"},
		{"a cancelled try and a paid one", oneAnswer{200, `{"data":[` + hit("pi_2", "att-1") + "," + hit("pi_1", "att-1") + `]}`}, gone, "", "", "approved"},
		{"only the cancelled one", oneAnswer{200, `{"data":[` + hit("pi_2", "att-1") + `]}`}, gone, "", "", "cancelled"},
		{"a cancelled try and an open one", oneAnswer{200, `{"data":[` + hit("pi_2", "att-1") + "," + hit("pi_3", "att-1") + `]}`}, gone, "", "", "pending"},
		{"open", oneAnswer{200, `{"data":[` + hit("pi_2", "att-1") + `]}`}, open, "", "", "pending"},
		{"none", oneAnswer{200, `{"data":[]}`}, "", "", "", "not_found"},
		{"of another sale", oneAnswer{200, `{"data":[` + hit("pi_1", "att-10") + `]}`}, "", "", "", "pending"},
		{"more pages", oneAnswer{200, `{"data":[` + hit("pi_1", "att-1") + `],"has_more":true}`}, "", "", "", "pending"},
		{"no list", oneAnswer{200, `{}`}, "", "", "", "pending"},
		{"search refused", oneAnswer{403, `{"error":{"type":"invalid_request_error"}}`}, "", "", "", "pending"},
		{"search 5xx", oneAnswer{500, `{"data":[]}`}, "", "", "", "pending"},
		{"search down", oneAnswer{-1, ""}, "", "", "", "pending"},
		{"an id that cannot be asked for", oneAnswer{200, `{"data":[]}`}, "", "att-1' OR status:'succeeded", "", "pending"},
		{"core has the reference", oneAnswer{-1, ""}, "", "", "pi_1", "approved"},
		{"core has another sale's reference", oneAnswer{-1, ""}, "", "att-2", "pi_1", "pending"},
	} {
		api := &oneStripe{answers: map[string]oneAnswer{getPI: {200, paid}, "GET /v1/payment_intents/pi_2": {200, c.second}, searchPI: c.search}}
		got := askStatus(t, api, memKV{}, eventPayload{Amount: 1250, Currency: "GBP", AuthorizeRequestID: c.id, TransactionRef: c.ref})
		if got["outcome"] != c.outcome {
			t.Errorf("%s: %v (calls %v)", c.name, got, api.calls)
		}
	}
	api := &oneStripe{answers: map[string]oneAnswer{searchPI: {200, `{"data":[]}`}}}
	askStatus(t, api, memKV{}, eventPayload{Amount: 1250})
	u, err := url.Parse(strings.TrimPrefix(api.calls[0], "GET "))
	if err != nil || u.Query().Get("query") != `metadata["ut_request_id"]:"att-1"` {
		t.Errorf("search %q (%v)", api.calls[0], err)
	}
}

// A capture or a release whose answer was lost.
func TestStatusOfACaptureAndARelease(t *testing.T) {
	captured := `{"id":"pi_1","status":"succeeded","currency":"gbp","amount":5000,"amount_received":4200}`
	gone := `{"id":"pi_1","status":"canceled","currency":"gbp","amount":5000}`
	for _, c := range []struct {
		kind, name string
		answer     oneAnswer
		ref        string
		outcome    string
	}{
		{"capture", "taken", oneAnswer{200, captured}, "pi_1", "approved"},
		{"capture", "another amount taken", oneAnswer{200, strings.Replace(captured, "4200", "5000", 1)}, "pi_1", "pending"},
		{"capture", "another currency", oneAnswer{200, strings.Replace(captured, "gbp", "eur", 1)}, "pi_1", "pending"},
		{"capture", "the hold stands", oneAnswer{200, heldMeta}, "pi_1", "declined"},
		{"capture", "the hold is gone", oneAnswer{200, gone}, "pi_1", "pending"},
		{"capture", "no answer", oneAnswer{-1, ""}, "pi_1", "pending"},
		{"capture", "no reference", oneAnswer{200, captured}, "", "pending"},
		{"capture", "bad reference", oneAnswer{200, captured}, "pi_1/../x", "pending"},
		{"release", "freed", oneAnswer{200, gone}, "pi_1", "approved"},
		{"release", "the hold stands", oneAnswer{200, heldMeta}, "pi_1", "declined"},
		{"release", "captured instead", oneAnswer{200, captured}, "pi_1", "pending"},
		{"something", "unknown kind", oneAnswer{200, captured}, "pi_1", "pending"},
	} {
		kv := memKV{}
		api := &oneStripe{answers: map[string]oneAnswer{getPI: c.answer, searchPI: {200, `{"data":[]}`}}}
		got := askStatus(t, api, kv, eventPayload{Kind: c.kind, AuthorizeRequestID: c.kind + ":h1:1", TransactionRef: c.ref, Amount: 4200, Currency: "GBP"})
		if got["outcome"] != c.outcome || c.outcome == "approved" && got["amount"] != 4200.0 {
			t.Errorf("%s, %s: %v", c.kind, c.name, got)
		}
	}
}

// slowCapture: the capture that lost its answer arrives between two looks.
type slowCapture struct{ reads int }

func (s *slowCapture) call(_, _, _, _ string) ([]byte, int, bool) {
	if s.reads++; s.reads == 1 {
		return []byte(heldMeta), 200, true
	}
	return []byte(`{"id":"pi_1","status":"succeeded","currency":"gbp","amount":5000,"amount_received":4200}`), 200, true
}

func TestStatusLooksTwiceBeforeItSaysTheHoldStands(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	p := eventPayload{Kind: "capture", AuthorizeRequestID: "capture:h1:1", TransactionRef: "pi_1", Amount: 4200, Currency: "GBP"}
	if got := answerMap(t, statusAnswer(&slowCapture{}, memKV{}, clk, p, "", true)); got["outcome"] != "approved" {
		t.Errorf("%v", got)
	}
	if waited := clk.t.Unix() - 1_700_000_000; waited < 2 || waited > 5 {
		t.Errorf("waited %d s of the till's 10", waited)
	}
}

func TestAHoldIsMarkedAtStripe(t *testing.T) {
	for _, hold := range []bool{false, true} {
		clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
		rec := &formStripe{}
		c := terminalCharger{api: rec, clk: clk, kv: memKV{}, sk: "sk_live_x", currency: "gbp", readerID: "tmr_1", requestID: "att-1", amount: 1250, start: clk.t, hold: hold}
		c.run()
		if strings.Contains(rec.form, "metadata[ut_hold]=1") != hold {
			t.Errorf("hold %v: %s", hold, rec.form)
		}
	}
}

type formStripe struct{ form string }

func (f *formStripe) call(_, path, form, _ string) ([]byte, int, bool) {
	if path == "/v1/payment_intents" {
		f.form = form
	}
	return nil, 0, false
}

func TestTheBuiltPluginAnswersStatusAndChargesNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the module")
	}
	h := newWasmHost(t)
	base := map[string]any{"op": "status", "method": "stripe", "kind": "authorize", "authorize_request_id": "att-1", "amount": 1250, "currency": "GBP", "reader_id": "tmr_1"}
	ask := func(key string, more map[string]any, pi oneAnswer) (string, string, []string) {
		h.settings["stripe_secret_key"] = key
		clear(h.kv)
		openAttempt(memKV(h.kv), "att-1")
		api := &oneStripe{answers: map[string]oneAnswer{getPI: pi, "POST": {200, `{"id":"pi_9"}`}}}
		h.charges = api
		p := maps.Clone(base)
		maps.Copy(p, more)
		if exit, _ := h.send("ask-1", "payment.stripe.status", p); exit != 0 {
			t.Errorf("exit %d", exit)
		}
		var ans struct{ Outcome, Error string }
		_ = json.Unmarshal([]byte(h.answer), &ans)
		return ans.Outcome, ans.Error, api.calls
	}
	for _, rc := range []int32{-2, -3} {
		h.kvGetRC = rc
		if outcome, er, _ := ask("sk_live_x", nil, oneAnswer{200, paidBodyFull}); outcome != "pending" || er != "record_unreadable" {
			t.Errorf("storage_get %d: %q %q", rc, outcome, er)
		}
	}
	h.kvGetRC = 0
	paid := oneAnswer{200, paidBodyFull}
	for _, c := range []struct {
		name, key   string
		more        map[string]any
		pi          oneAnswer
		outcome, er string
	}{
		{"paid", "sk_live_x", nil, paid, "approved", ""},
		{"key refused", "sk_live_x", nil, oneAnswer{401, "{}"}, "pending", "invalid_secret_key"},
		{"no key", "", nil, paid, "pending", "no_secret_key"},
		{"app, no token", "sk_live_x", map[string]any{"host_credential_required": true}, paid, "pending", "invalid_host_credential"},
		{"app token refused", "", map[string]any{"host_credential": "rk_live_x1234567890", "host_mode": "live"}, oneAnswer{401, "{}"}, "pending", "invalid_host_credential"},
	} {
		outcome, er, calls := ask(c.key, c.more, c.pi)
		if outcome != c.outcome || er != c.er {
			t.Errorf("%s: %q %q", c.name, outcome, er)
		}
		if strings.Contains(strings.Join(calls, " "), "POST") {
			t.Errorf("%s: calls %v", c.name, calls)
		}
		if _, wrote := h.kv["last_txn"]; wrote {
			t.Errorf("%s: recorded as a payment", c.name)
		}
	}
}

const paidBodyFull = `{"id":"pi_1","status":"succeeded","currency":"gbp","amount":1250,"amount_received":1250,"metadata":{"ut_request_id":"att-1"}}`

// unreadableKV: the host answered, but not with the value (for example -3).
type unreadableKV struct{ memKV }

func (unreadableKV) lookup(string) (string, error) { return "", errors.New("host code -3") }

func TestStatusDoesNotTakeAnUnreadableRecordForNoRecord(t *testing.T) {
	search := oneAnswer{200, `{"data":[]}`}
	for name, kv := range map[string]kvStore{"storage error": unreadableKV{memKV{}}, "damaged": memKV{attemptsKey: "{not json"}} {
		api := &oneStripe{answers: map[string]oneAnswer{searchPI: search}}
		if got := askStatus(t, api, kv, eventPayload{Amount: 1250}); got["outcome"] != "pending" {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestStatusWithoutARequestIDIsPending(t *testing.T) {
	api := &oneStripe{answers: map[string]oneAnswer{getPI: {200, strings.Replace(paidBodyFull, "att-1", "someone-else", 1)}}}
	got := answerMap(t, statusAnswer(api, memKV{}, &fakeClock{}, eventPayload{Kind: "authorize", TransactionRef: "pi_1", Amount: 1250, Currency: "GBP"}, "", false))
	if got["outcome"] != "pending" {
		t.Errorf("%v", got)
	}
}

// Two paid payments under one request: the customer paid twice. One clean
// approval would hide the second.
func TestStatusOfTwoPaymentsUnderOneRequest(t *testing.T) {
	hit := `{"id":"pi_1","metadata":{"ut_request_id":"att-1"}},{"id":"pi_2","metadata":{"ut_request_id":"att-1"}}`
	paid2 := strings.Replace(pi("pi_1", "succeeded", 1250, 0, ""), "pi_1", "pi_2", 1)
	api := &oneStripe{answers: map[string]oneAnswer{getPI: {200, pi("pi_1", "succeeded", 1250, 0, "")}, "GET /v1/payment_intents/pi_2": {200, paid2}, searchPI: {200, `{"data":[` + hit + `]}`}}}
	if got := askStatus(t, api, memKV{}, eventPayload{Amount: 1250, Currency: "GBP"}); got["outcome"] != "pending" || got["error"] != "paid_twice" {
		t.Errorf("%v", got)
	}
}

func TestTheLogNamesAMissingPermission(t *testing.T) {
	if got := hostCode(-2, "blob:own"); !strings.Contains(got, "blob:own not granted") {
		t.Errorf("%q", got)
	}
	if got := hostCode(-5, "blob:own"); got != "host code -5" {
		t.Errorf("%q", got)
	}
}

// Storage works, blob:own is not granted: the record in storage is used. No
// fallback blob can exist without that permission.
func TestStatusUsesStorageWhenBlobsAreNotGranted(t *testing.T) {
	raw := memKV{}
	openAttempt(raw, "att-1")
	blobs := newFakeBlobs()
	blobs.deny = true
	api := &oneStripe{answers: map[string]oneAnswer{getPI: {200, paidBodyFull}}}
	if got := askStatus(t, api, overflowKV{raw: raw, blobs: blobs}, eventPayload{Amount: 1250, Currency: "GBP"}); got["outcome"] != "approved" {
		t.Errorf("%v", got)
	}
}

// Any other error on the fallback blob: it may hold the newer value.
func TestAnUnreadableFallbackBlobIsAnError(t *testing.T) {
	raw := memKV{}
	openAttempt(raw, "att-1")
	for _, name := range []string{fallbackBlob, oldFallbackBlob} {
		blobs := newFakeBlobs()
		kv := overflowKV{raw: raw, blobs: blobs}
		if name == oldFallbackBlob {
			kv.raw = memKV{} // the old blob is read only when storage has nothing
		}
		blobs.failGet = name + attemptsKey
		if _, err := kv.lookup(attemptsKey); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// storage_get -1 is "no value", not an error.
func TestTheBuiltPluginTakesNoValueForNoRecord(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the module")
	}
	h := newWasmHost(t)
	h.settings["stripe_secret_key"] = "sk_live_x"
	clear(h.kv)
	h.charges = &oneStripe{answers: map[string]oneAnswer{getPI: {200, paidBodyFull}}}
	h.send("ask-1", "payment.stripe.status", map[string]any{"op": "status", "kind": "authorize", "authorize_request_id": "att-1", "amount": 1250, "currency": "GBP", "transaction_ref": "pi_1"})
	if !strings.Contains(h.answer, `"outcome":"approved"`) {
		t.Errorf("%s", h.answer)
	}
}

// Only "not granted" (-2) means that no fallback blob can exist. Any other
// refusal may hide the newer value.
func TestTheBuiltPluginTellsNotGrantedFromABrokenBlob(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the module")
	}
	h := newWasmHost(t)
	h.settings["stripe_secret_key"] = "sk_live_x"
	for rc, want := range map[int32]string{-2: `"outcome":"approved"`, -3: `"error":"record_unreadable"`, -6: `"error":"record_unreadable"`} {
		clear(h.kv)
		openAttempt(memKV(h.kv), "att-1")
		h.blobRC = rc
		h.charges = &oneStripe{answers: map[string]oneAnswer{getPI: {200, paidBodyFull}}}
		h.send("ask-1", "payment.stripe.status", map[string]any{"op": "status", "kind": "authorize", "authorize_request_id": "att-1", "amount": 1250, "currency": "GBP"})
		if !strings.Contains(h.answer, want) {
			t.Errorf("blob_get_open %d: %s", rc, h.answer)
		}
	}
	h.blobRC = 0
}
