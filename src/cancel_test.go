//go:build !wasip1

package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// payment.stripe.cancel (ut-docs reference/payment-provider-contract.md A,
// ".cancel is ADR-0201's abort"): it only asks; the running authorize or a
// later .status gives the verdict. It never cancels another payment.

const readerShowsPI1 = `{"id":"tmr_1","action":{"type":"process_payment_intent","status":"in_progress","process_payment_intent":{"payment_intent":"pi_1"}}}`

func cancelAt(t *testing.T, api stripeAPI, kv kvStore, now time.Time, p eventPayload) map[string]any {
	t.Helper()
	if p.AuthorizeRequestID == "" {
		p.AuthorizeRequestID = "att-1"
	}
	return answerMap(t, cancelAnswer(api, kv, p, time.Now()))
}

func TestCancelStopsTheReaderAndThePaymentOfThisRequest(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	for _, c := range []struct {
		name   string
		reader oneAnswer
		stop   bool // cancel_action sent
	}{
		{"the reader shows it", oneAnswer{200, readerShowsPI1}, true},
		{"the reader shows another payment", oneAnswer{200, strings.Replace(readerShowsPI1, "pi_1", "pi_9", 1)}, false},
		{"the reader is idle", oneAnswer{200, `{"id":"tmr_1","action":null}`}, false},
		{"the reader cannot be read", oneAnswer{500, "{}"}, false},
	} {
		kv := memKV{}
		_ = putAttempt(kv, attemptEntry{ID: "att-1", Ref: "pi_1", Reader: "tmr_1"})
		api := &oneStripe{answers: map[string]oneAnswer{getReader: c.reader, getPI: {200, waiting}, "POST": {200, `{"status":"canceled"}`}}}
		got := cancelAt(t, api, kv, now, eventPayload{ReaderID: "tmr_2"})
		calls := strings.Join(api.calls, ", ")
		if got["ok"] != true || !strings.Contains(calls, "POST /v1/payment_intents/pi_1/cancel") {
			t.Errorf("%s: %v, calls %s", c.name, got, calls)
		}
		if strings.Contains(calls, "tmr_1/cancel_action") != c.stop || strings.Contains(calls, "tmr_2") {
			t.Errorf("%s: calls %s", c.name, calls)
		}
	}
}

func TestCancelTouchesNothingElse(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	for name, rec := range map[string]attemptEntry{
		"another request": {ID: "att-2", Ref: "pi_1", Reader: "tmr_1"},
		"already over":    {ID: "att-1", Ref: "pi_1", Reader: "tmr_1", Done: true, Seq: 1},
	} {
		kv := memKV{}
		_ = putAttempt(kv, rec)
		api := &oneStripe{answers: map[string]oneAnswer{getReader: {200, readerShowsPI1}, "POST": {200, "{}"}}}
		got := cancelAt(t, api, kv, now, eventPayload{ReaderID: "tmr_1"})
		if got["ok"] != true || strings.Contains(strings.Join(api.calls, " "), "POST") {
			t.Errorf("%s: %v, calls %v", name, got, api.calls)
		}
	}
}

// The cancel came before the authorize stored its payment: it is written down,
// and the authorize does not put the payment on the reader.
func TestACancelBeforeThePaymentIsKnownStopsIt(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	kv := memKV{}
	if got := cancelAt(t, &oneStripe{}, kv, clk.t, eventPayload{}); got["ok"] != true {
		t.Fatalf("%v", got)
	}
	api := &oneStripe{answers: map[string]oneAnswer{
		"POST /v1/payment_intents": {200, `{"id":"pi_1"}`}, "POST /v1/payment_intents/pi_1/cancel": {200, `{"status":"canceled"}`},
		"POST /v1/terminal": {200, "{}"}}}
	c := terminalCharger{api: api, clk: clk, kv: kv, sk: "sk_live_x", currency: "gbp", readerID: "tmr_1", requestID: "att-1", amount: 1250, start: clk.t}
	if out := c.run(); out.approved || out.reason != declineCancelled {
		t.Errorf("%+v", out)
	}
	if strings.Contains(strings.Join(api.calls, " "), "process_payment_intent") {
		t.Errorf("sent to the reader: %v", api.calls)
	}
	// The try ended for certain: the next one of the same request id is not touched.
	if e, _ := findAttempt(kv, "att-1"); e.Seq != 1 || cancelAsked(kv, "att-1", e.Seq) {
		t.Errorf("the cancel reaches the next try: %+v", e)
	}
}

// The cancel comes while the customer is at the reader.
func TestTheRunningAuthorizeHonoursACancel(t *testing.T) {
	for _, tapped := range []bool{false, true} {
		clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
		f := newFakeStripe(clk)
		if tapped {
			f.tapAt = time.Second
		}
		kv := memKV{}
		c := newCharger(f, kv, "att-1")
		c.start = clk.t
		polls := 0
		c.api = hookStripe{f, func(method, path string) {
			if method == "GET" && strings.HasPrefix(path, "/v1/payment_intents/") {
				if polls++; polls == 3 {
					_ = noteCancel(kv, "att-1", 0, time.Now())
				}
			}
		}}
		out := c.run()
		switch {
		case tapped && !out.approved:
			t.Errorf("tapped: %+v", out)
		case !tapped && (out.approved || out.reason != declineCancelled || clk.t.Sub(c.start) > 10*time.Second):
			t.Errorf("not tapped: %+v after %s", out, clk.t.Sub(c.start))
		}
	}
}

type hookStripe struct {
	inner  stripeAPI
	before func(method, path string)
}

func (h hookStripe) call(method, path, form, idem string) ([]byte, int, bool) {
	h.before(method, path)
	return h.inner.call(method, path, form, idem)
}

func TestCancelWhenItCannotWriteOrRead(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	if got := cancelAt(t, &oneStripe{}, refusingKV{memKV{}}, now, eventPayload{}); got["ok"] != false || got["error"] != "cancel_not_recorded" {
		t.Errorf("write refused: %v", got)
	}
	if got := cancelAt(t, &oneStripe{}, unreadableKV{memKV{}}, now, eventPayload{}); got["ok"] != false || got["error"] != "record_unreadable" {
		t.Errorf("read refused: %v", got)
	}
	if got := cancelAt(t, &oneStripe{}, memKV{}, now, eventPayload{AuthorizeRequestID: "a b"}); got["ok"] != false {
		t.Errorf("bad id: %v", got)
	}
}

func TestTheBuiltPluginTakesACancel(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the module")
	}
	h := newWasmHost(t)
	for _, c := range []struct {
		name, key string
		more      map[string]any
		ok        bool
		er        string
	}{
		{"own key", "sk_live_x", nil, true, ""},
		{"no key", "", nil, false, "no_secret_key"},
		{"app, no token", "sk_live_x", map[string]any{"host_credential_required": true}, false, "invalid_host_credential"},
	} {
		h.settings = map[string]string{"stripe_secret_key": c.key}
		clear(h.kv)
		h.charges = &oneStripe{answers: map[string]oneAnswer{}}
		p := map[string]any{"authorize_request_id": "att-1", "method": "stripe", "reader_id": "tmr_1"}
		for k, v := range c.more {
			p[k] = v
		}
		if exit, _ := h.send("cancel-1", "payment.stripe.cancel", p); exit != 0 {
			t.Errorf("%s: exit %d", c.name, exit)
		}
		var ans struct {
			OK    bool
			Error string
		}
		_ = json.Unmarshal([]byte(h.answer), &ans)
		if ans.OK != c.ok || ans.Error != c.er {
			t.Errorf("%s: %s", c.name, h.answer)
		}
		// Written down whatever the key: the running authorize has its own.
		if !cancelAsked(memKV(h.kv), "att-1", 0) {
			t.Errorf("%s: not written down", c.name)
		}
		if _, wrote := h.kv["last_txn"]; wrote {
			t.Errorf("%s: recorded as a payment", c.name)
		}
	}
}

var _ = errors.New

// Cancelled at Stripe by someone else while the customer is at the reader: the
// till's word for it is "cancelled".
func TestAPaymentCancelledDuringThePollSaysCancelled(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	f := newFakeStripe(clk)
	c := newCharger(f, memKV{}, "att-1")
	c.start = clk.t
	polls := 0
	c.api = hookStripe{f, func(method, path string) {
		if method == "GET" && strings.HasPrefix(path, "/v1/payment_intents/") {
			if polls++; polls == 3 {
				for _, p := range f.pis {
					p.status = "canceled"
				}
			}
		}
	}}
	if out := c.run(); out.reason != declineCancelled || !out.notCharged {
		t.Errorf("%+v", out)
	}
}

func TestTheBuiltPluginPutsTheShopIDOnThePayment(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the module")
	}
	h := newWasmHost(t)
	h.settings = map[string]string{"stripe_secret_key": "sk_live_x"}
	rec := &formStripe{}
	h.charges = rec
	h.send("att-1", "payment.stripe.authorize", map[string]any{"amount": 1250, "currency": "GBP", "reader_id": "tmr_1", "store_id": "store-7"})
	if !strings.Contains(rec.form, "metadata[ut_store]=store-7") {
		t.Errorf("%q", rec.form)
	}
}
