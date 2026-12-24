//go:build !wasip1

package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Pay again after an unknown payment: the earlier payment is looked up before
// anything else, and until it is settled no refusal frees the sale. Till
// v0.45.0 takes every code but outcome_unknown as "not paid" and lets the
// cashier take cash.

// oneStripe answers by path prefix ("METHOD path"); the longest match wins.
type oneStripe struct {
	answers map[string]oneAnswer
	calls   []string
}

type oneAnswer struct {
	status int // -1: no answer
	body   string
}

func (o *oneStripe) call(m, p, _, _ string) ([]byte, int, bool) {
	o.calls = append(o.calls, m+" "+p)
	best := ""
	for k := range o.answers {
		if strings.HasPrefix(m+" "+p, k) && len(k) > len(best) {
			best = k
		}
	}
	a, ok := o.answers[best]
	if !ok || a.status < 0 {
		return nil, 0, false
	}
	return []byte(a.body), a.status, true
}

const (
	getPI     = "GET /v1/payment_intents/pi_1"
	getReader = "GET /v1/terminal/readers/"
	paidBody  = `{"id":"pi_1","status":"succeeded","amount":1250}`
)

func openAttempt(kv kvStore, id string) { _ = putAttempt(kv, attemptEntry{ID: id, Ref: "pi_1"}) }

// App-connected (host credential) and own key, on a reader.
func TestPayAgainLooksUpTheEarlierPaymentBeforeTheReader(t *testing.T) {
	for _, mode := range []string{"", "live"} {
		for name, reader := range map[string]oneAnswer{"5xx": {500, "{}"}, "no answer": {-1, ""}, "401": {401, "{}"}, "gone": {404, "{}"}, "other mode": {200, `{"livemode":false}`}} {
			for pi, want := range map[string]outcome{
				paidBody:                {approved: true},
				`{"error":{}}`:          {reason: "outcome_unknown"},
				`{"status":"canceled"}`: {},
			} {
				api := &oneStripe{answers: map[string]oneAnswer{getPI: {200, pi}, getReader: reader, "POST": {500, "{}"}}}
				clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
				kv := memKV{}
				openAttempt(kv, "att-1")
				c := &terminalCharger{api: api, clk: clk, kv: kv, sk: "sk_live_x", currency: "gbp", readerID: "tmr_1", hostMode: mode, requestID: "att-1", amount: 1250, start: clk.t}
				out := c.run()
				if api.calls[0] != getPI {
					t.Errorf("mode %q, reader %s: first call %s", mode, name, api.calls[0])
				}
				if strings.Contains(pi, "canceled") { // settled: a refusal may free the sale
					if mode != "" && (out.approved || out.reason == "outcome_unknown") {
						t.Errorf("mode %q, reader %s, earlier one cancelled: %+v", mode, name, out)
					}
				} else if out.approved != want.approved || out.reason != want.reason {
					t.Errorf("mode %q, reader %s, PaymentIntent %s: %+v", mode, name, pi, out)
				}
			}
		}
	}
}

// A payment that ended for certain is not open any more: the next refusal says
// what it is.
func TestADefiniteEndClosesTheAttempt(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	f := newFakeStripe(clk)
	kv := memKV{}
	if out := run(t, newCharger(f, kv, "att-1"), clk); out.reason != "reader_timeout" {
		t.Fatalf("%+v", out)
	}
	if e, ok := findAttempt(kv, "att-1"); !ok || e.open() || e.Seq != 1 {
		t.Fatalf("%+v %v", e, ok)
	}
}

// The reader was changed between the two tries: the prompt to stop is on the
// first one, and the other may be busy with another sale.
func TestPayAgainStopsTheReaderOfTheEarlierTry(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	api := &oneStripe{answers: map[string]oneAnswer{
		"POST /v1/payment_intents": {200, `{"id":"pi_1"}`}, getPI: {500, "{}"}, "POST /v1/terminal": {500, "{}"}, "POST /v1/payment_intents/pi_1/cancel": {500, "{}"}}}
	kv := memKV{}
	c := terminalCharger{api: api, clk: clk, kv: kv, sk: "sk_live_x", currency: "gbp", readerID: "tmr_1", requestID: "att-1", amount: 1250, start: clk.t}
	if out := c.run(); out.reason != "outcome_unknown" {
		t.Fatalf("%+v", out)
	}
	api.calls = nil
	c.readerID, c.start = "tmr_2", clk.t
	if out := c.run(); out.reason != "outcome_unknown" {
		t.Fatalf("%+v", out)
	}
	all := strings.Join(api.calls, "\n")
	if !strings.Contains(all, "tmr_1/cancel_action") || strings.Contains(all, "tmr_2") {
		t.Fatalf("calls:\n%s", all)
	}
}

// Tap to Pay: whatever goes wrong at the lookup, the sale stays locked.
func TestTapAgainStaysUnknownUntilTheEarlierPaymentIsSettled(t *testing.T) {
	for _, code := range []string{"provider_unavailable", "not_onboarded", "disabled", "device_role_forbidden", "currency_mismatch", "http_502", "offline"} {
		b, kv := newBroker()
		b.statusAns = []string{`{"error":{"code":"` + code + `"}}`}
		_ = putTapAttempt(kv, tapAttempt{ID: "att-1", State: "pending", Amount: 1000, Currency: "gbp"})
		if out := tapAuthorize(b, kv, authEv("att-1"), 1); out.kind != tapPending || strings.Contains(strings.Join(b.calls, " "), "tap") {
			t.Errorf("%s: %+v, calls %v", code, out, b.calls)
		}
	}
}

// main.go refuses for the key, the currency and the reader before the reader
// flow starts. The built module, on all three entries.
func TestTheBuiltPluginSettlesTheEarlierPaymentFirst(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the module")
	}
	h := newWasmHost(t)
	pay := func(more map[string]any) map[string]any {
		p := map[string]any{"amount": 1250, "currency": "GBP", "reader_id": "tmr_1"}
		for k, v := range more {
			p[k] = v
		}
		return p
	}
	app := map[string]any{"host_credential": "rk_live_x1234567890", "host_mode": "live", "host_credential_required": true}
	for _, c := range []struct {
		name     string
		key      string
		settings map[string]string
		payload  map[string]any
		method   string
		usable   bool   // the earlier payment can be looked up
		alone    string // the refusal without an earlier payment
	}{
		{"no key", "", nil, pay(nil), "stripe", false, "no_secret_key"},
		{"no app credential", "sk_live_x", nil, pay(map[string]any{"host_credential_required": true}), "stripe", false, "invalid_host_credential"},
		{"bad reader id", "sk_live_x", nil, pay(map[string]any{"reader_id": "nonsense"}), "stripe", true, "invalid_reader"},
		{"no reader", "sk_live_x", nil, pay(map[string]any{"reader_id": ""}), "stripe", true, "no_reader_chosen"},
		{"other currency", "sk_live_x", map[string]string{"currency": "EUR"}, pay(nil), "stripe", true, "currency_mismatch"},
		{"hold not on", "sk_live_x", nil, pay(map[string]any{"hold": true}), "stripe", false, "hold_not_supported"},
		{"app, reader 5xx", "", nil, pay(app), "stripe", true, "reader_error"},
		{"tap, hold", "", nil, pay(map[string]any{"hold": true}), "stripe_tap", false, "hold_not_supported"},
	} {
		h.settings = map[string]string{"stripe_secret_key": c.key}
		for k, v := range c.settings {
			h.settings[k] = v
		}
		ask := func(pi oneAnswer, open bool) string {
			clear(h.kv)
			if open && c.method == "stripe" {
				openAttempt(memKV(h.kv), "att-1")
			} else if open {
				raw, _ := json.Marshal([]tapAttempt{{ID: "att-1", State: "pending", Amount: 1250, Currency: "gbp"}})
				h.kv[tapAttemptsKey] = string(raw)
			}
			h.charges = &oneStripe{answers: map[string]oneAnswer{getPI: pi, getReader: {500, "{}"}, "POST": {500, "{}"}}}
			exit, code := h.send("att-1", "payment."+c.method+".authorize", c.payload)
			if exit == 0 {
				return "paid"
			}
			return code
		}
		if got := ask(oneAnswer{500, "{}"}, false); got != c.alone {
			t.Errorf("%s, no earlier payment: %q, want %q", c.name, got, c.alone)
		}
		if got := ask(oneAnswer{500, "{}"}, true); got != "outcome_unknown" {
			t.Errorf("%s, earlier payment not settled: %q", c.name, got)
		}
		if !c.usable {
			continue
		}
		if got := ask(oneAnswer{200, paidBody}, true); got != "paid" {
			t.Errorf("%s, earlier payment went through: %q", c.name, got)
		}
		if got := ask(oneAnswer{200, `{"status":"canceled"}`}, true); got != c.alone {
			t.Errorf("%s, earlier payment cancelled: %q, want %q", c.name, got, c.alone)
		}
	}

	// Settled, but that cannot be written down: the refusal is still certain.
	h.settings = map[string]string{"stripe_secret_key": "sk_live_x"}
	clear(h.kv)
	openAttempt(memKV(h.kv), "att-1")
	h.kvFails, h.blobs.quota = true, 0
	h.charges = &oneStripe{answers: map[string]oneAnswer{getPI: {200, `{"status":"canceled"}`}}}
	if _, code := h.send("att-1", "payment.stripe.authorize", pay(map[string]any{"reader_id": ""})); code != "no_reader_chosen" {
		t.Errorf("settled, storage broken: %q", code)
	}
}
