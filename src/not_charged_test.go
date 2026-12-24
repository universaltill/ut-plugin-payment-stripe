//go:build !wasip1

package main

import (
	"strings"
	"testing"
	"time"
)

// "not_charged": true (contract, Refund section): Stripe confirmed that no try of
// this request id took money. Never for network_error, never for an unknown.

func TestNotChargedOnlyWhenStripeConfirmedIt(t *testing.T) {
	cancelled := oneAnswer{200, `{"status":"canceled"}`}
	for _, c := range []struct {
		name    string
		answers map[string]oneAnswer
		kv      kvStore
		earlier bool
		reason  string
		not     bool
	}{
		{"reader refused, cancelled", map[string]oneAnswer{"POST /v1/payment_intents": {200, `{"id":"pi_1"}`}, "POST /v1/terminal": {400, `{"error":{"code":"terminal_reader_offline"}}`}, "POST /v1/payment_intents/pi_1/cancel": cancelled}, memKV{}, false, "terminal_reader_offline", true},
		{"key refused", map[string]oneAnswer{"POST /v1/payment_intents": {401, "{}"}}, memKV{}, false, "invalid_secret_key", true},
		{"no answer to the create", map[string]oneAnswer{"POST /v1/payment_intents": {-1, ""}}, memKV{}, false, "network_error", false},
		{"no answer from the reader, cancelled", map[string]oneAnswer{"POST /v1/payment_intents": {200, `{"id":"pi_1"}`}, "POST /v1/terminal": {-1, ""}, "POST /v1/payment_intents/pi_1/cancel": cancelled}, memKV{}, false, "network_error", false},
		{"not known", map[string]oneAnswer{"POST /v1/payment_intents": {200, `{"id":"pi_1"}`}, "POST /v1/terminal": {500, "{}"}, "POST": {500, "{}"}}, memKV{}, false, "outcome_unknown", false},
		{"no answer from the reader check", map[string]oneAnswer{getReader: {-1, ""}}, memKV{}, false, "network_error", false},
		{"record unreadable", map[string]oneAnswer{"POST /v1/payment_intents": {401, "{}"}}, unreadableKV{memKV{}}, false, "invalid_secret_key", false},
		{"earlier try cancelled, then refused", map[string]oneAnswer{getPI: {200, `{"status":"canceled"}`}, "POST /v1/payment_intents": {401, "{}"}}, memKV{}, true, "invalid_secret_key", true},
	} {
		clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
		if c.earlier {
			openAttempt(c.kv, "att-1")
		}
		api := &oneStripe{answers: c.answers}
		ch := terminalCharger{api: api, clk: clk, kv: c.kv, sk: "sk_live_x", currency: "gbp", readerID: "tmr_1", requestID: "att-1", amount: 1250, start: clk.t}
		if strings.HasPrefix(c.name, "no answer from the reader check") {
			ch.hostMode = "live"
		}
		out := ch.run()
		if out.reason != c.reason || out.notCharged != c.not {
			t.Errorf("%s: %+v", c.name, out)
		}
	}
}

func TestNotChargedAfterTheTimeoutAndTheCardDecline(t *testing.T) {
	for name, decline := range map[string]bool{"no tap": false, "card declined": true} {
		clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
		f := newFakeStripe(clk)
		if decline {
			f.declineAt = 2 * time.Second
		}
		out := run(t, newCharger(f, memKV{}, "att-1"), clk)
		if out.approved || !out.notCharged {
			t.Errorf("%s: %+v", name, out)
		}
	}
}

func TestTheDeclineCarriesNotChargedAsABoolean(t *testing.T) {
	m := answerMap(t, declineAnswer(1250, "gbp", "reader_timeout", true))
	if m["not_charged"] != true {
		t.Errorf("%v", m)
	}
	if b := string(declineAnswer(1250, "gbp", "reader_timeout", false)); strings.Contains(b, "not_charged") {
		t.Errorf("%s", b)
	}
}

func TestTheBuiltPluginSendsNotCharged(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the module")
	}
	h := newWasmHost(t)
	h.settings = map[string]string{"stripe_secret_key": "sk_live_x"}
	pay := map[string]any{"amount": 1250, "currency": "GBP", "reader_id": "tmr_1"}
	for name, c := range map[string]struct {
		reader oneAnswer
		want   string
	}{
		"refused, cancelled": {oneAnswer{400, `{"error":{"code":"terminal_reader_offline"}}`}, `"not_charged":true`},
		"no answer":          {oneAnswer{-1, ""}, ""},
	} {
		clear(h.kv)
		h.charges = &oneStripe{answers: map[string]oneAnswer{"POST /v1/payment_intents": {200, `{"id":"pi_1"}`}, "POST /v1/terminal": c.reader,
			"POST /v1/payment_intents/pi_1/cancel": {200, `{"status":"canceled"}`}}}
		h.send("att-"+name, "payment.stripe.authorize", pay)
		if got := strings.Contains(h.answer, `"not_charged":true`); got != (c.want != "") {
			t.Errorf("%s: %s", name, h.answer)
		}
	}
}
