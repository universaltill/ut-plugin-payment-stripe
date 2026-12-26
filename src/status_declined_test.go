//go:build !wasip1

package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// ut-docs#8859: the card was declined and the till missed the answer. Stripe
// leaves such a payment open, so it is over only when the reader no longer
// collects it: until then the next tap could still pay it, and freeing the sale
// would let the customer pay twice.

const declinedErr = `,"last_payment_error":{"code":"card_declined","decline_code":"insufficient_funds"}`

func readerBody(action string) string {
	return fmt.Sprintf(`{"id":"tmr_1","object":"terminal.reader","action":%s}`, action)
}

func processing(ref, status string) string {
	return readerBody(fmt.Sprintf(`{"type":"process_payment_intent","status":%q,"process_payment_intent":{"payment_intent":%q}}`, status, ref))
}

// failedAs: the reader gave this payment up; code "" leaves failure_code out.
func failedAs(code string) string {
	if code != "" {
		code = fmt.Sprintf(`"failure_code":%q,`, code)
	}
	return readerBody(`{"type":"process_payment_intent","status":"failed",` + code + `"process_payment_intent":{"payment_intent":"pi_1"}}`)
}

func TestStatusOfADeclinedCard(t *testing.T) {
	declined := oneAnswer{200, pi("pi_1", "requires_payment_method", 0, 0, declinedErr)}
	open := oneAnswer{200, pi("pi_1", "requires_payment_method", 0, 0, "")}
	for _, c := range []struct {
		name    string
		payment oneAnswer
		reader  oneAnswer
		on      string // the reader on record
		want    string
	}{
		{"the reader gave up", declined, oneAnswer{200, failedAs("card_declined")}, "tmr_1", "declined"},
		{"the reader has another payment now", declined, oneAnswer{200, processing("pi_9", "in_progress")}, "tmr_1", "declined"},
		{"the reader was stopped", declined, oneAnswer{200, readerBody("null")}, "tmr_1", "declined"},

		// Stripe may still have the payment when the reader lost its connection.
		{"the reader lost its connection", declined, oneAnswer{200, failedAs("connection_error")}, "tmr_1", "pending"},
		{"failed, no reason given", declined, oneAnswer{200, failedAs("")}, "tmr_1", "pending"},
		{"the reader still asks (PIN, another card)", declined, oneAnswer{200, processing("pi_1", "in_progress")}, "tmr_1", "pending"},
		{"the reader says it went through", declined, oneAnswer{200, processing("pi_1", "succeeded")}, "tmr_1", "pending"},
		{"a new word", declined, oneAnswer{200, processing("pi_1", "paused")}, "tmr_1", "pending"},
		{"another kind of action", declined, oneAnswer{200, readerBody(`{"type":"collect_inputs","status":"in_progress"}`)}, "tmr_1", "pending"},
		{"another kind of action that names a payment", declined, oneAnswer{200, readerBody(`{"type":"later","status":"failed","failure_code":"card_declined","process_payment_intent":{"payment_intent":"pi_1"}}`)}, "tmr_1", "pending"},
		{"no payment named", declined, oneAnswer{200, readerBody(`{"type":"process_payment_intent","status":"failed","failure_code":"card_declined"}`)}, "tmr_1", "pending"},
		{"no action in the answer", declined, oneAnswer{200, `{"id":"tmr_1"}`}, "tmr_1", "pending"},
		{"another reader's answer", declined, oneAnswer{200, strings.Replace(readerBody("null"), "tmr_1", "tmr_2", 1)}, "tmr_1", "pending"},
		{"reader not JSON", declined, oneAnswer{200, "<html>"}, "tmr_1", "pending"},
		{"reader 5xx", declined, oneAnswer{500, readerBody("null")}, "tmr_1", "pending"},
		{"reader not reached", declined, oneAnswer{-1, ""}, "tmr_1", "pending"},
		{"no reader on record", declined, oneAnswer{200, readerBody("null")}, "", "pending"},
		{"a reader id that cannot be asked for", declined, oneAnswer{200, readerBody("null")}, "tmr_1/../x", "pending"},
		{"no card was declined", open, oneAnswer{200, failedAs("customer_canceled")}, "tmr_1", "pending"},
		{"no card was declined, reader stopped", open, oneAnswer{200, readerBody("null")}, "tmr_1", "pending"},
	} {
		kv := memKV{}
		_ = putAttempt(kv, attemptEntry{ID: "att-1", Ref: "pi_1", Reader: c.on})
		api := &oneStripe{answers: map[string]oneAnswer{getPI: c.payment, getReader: c.reader}}
		got := askStatus(t, api, kv, eventPayload{Amount: 1250, Currency: "GBP"})
		if got["outcome"] != c.want {
			t.Errorf("%s: %v, want %s (calls %v)", c.name, got, c.want, api.calls)
		}
	}
}

// lateTap: the declined payment changes while the plugin waits.
type lateTap struct {
	clk            *fakeClock
	start          time.Time
	reader, second string
}

func (l *lateTap) call(_, p, _, _ string) ([]byte, int, bool) {
	if strings.HasPrefix(p, "/v1/terminal/readers/") {
		return []byte(l.reader), 200, true
	}
	if l.clk.t.Sub(l.start) < 2*time.Second {
		return []byte(pi("pi_1", "requires_payment_method", 0, 0, declinedErr)), 200, true
	}
	return []byte(l.second), 200, true
}

func TestStatusWaitsAndLooksAgainBeforeItSaysDeclined(t *testing.T) {
	for name, reader := range map[string]string{"gave up": failedAs("card_declined"), "other payment": processing("pi_9", "in_progress"), "stopped": readerBody("null")} {
		for want, second := range map[string]string{
			"approved":  pi("pi_1", "succeeded", 1250, 0, ""),
			"pending":   pi("pi_1", "processing", 0, 0, declinedErr),
			"cancelled": pi("pi_1", "canceled", 0, 0, declinedErr),
			"declined":  pi("pi_1", "requires_payment_method", 0, 0, declinedErr),
		} {
			kv := memKV{}
			_ = putAttempt(kv, attemptEntry{ID: "att-1", Ref: "pi_1", Reader: "tmr_1"})
			clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
			api := &lateTap{clk: clk, start: clk.t, reader: reader, second: second}
			got := answerMap(t, statusAnswer(api, kv, clk, eventPayload{Kind: "authorize", AuthorizeRequestID: "att-1", Amount: 1250, Currency: "GBP"}, "", false))
			if got["outcome"] != want {
				t.Errorf("%s, then %s: %v", name, want, got)
			}
			if waited := clk.t.Sub(api.start); waited > 5*time.Second {
				t.Errorf("%s: waited %s of the till's 10", name, waited)
			}
		}
	}
}

// With two cards on one sale the till can send the same request again after
// "declined". The declined payment is still open then, so it must be cancelled
// before a new one is made.
func TestPayAgainAfterDeclinedCancelsTheOldPaymentFirst(t *testing.T) {
	const cancel = "POST /v1/payment_intents/pi_1/cancel"
	kv := memKV{}
	_ = putAttempt(kv, attemptEntry{ID: "att-1", Ref: "pi_1", Reader: "tmr_1"})
	for _, cancelled := range []bool{false, true} { // in this order: the first leaves the record open
		answer := oneAnswer{500, "{}"}
		if cancelled {
			answer = oneAnswer{200, `{"status":"canceled"}`}
		}
		api := &oneStripe{answers: map[string]oneAnswer{
			getPI: {200, pi("pi_1", "requires_payment_method", 0, 0, declinedErr)}, getReader: {200, failedAs("card_declined")},
			"POST /v1/terminal": {200, "{}"}, cancel: answer, "POST /v1/payment_intents": {500, "{}"}}}
		clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
		if got := answerMap(t, statusAnswer(api, kv, clk, eventPayload{Kind: "authorize", AuthorizeRequestID: "att-1", Amount: 1250, Currency: "GBP"}, "", false)); got["outcome"] != "declined" {
			t.Fatalf("%v", got)
		}
		api.calls = nil
		c := &terminalCharger{api: api, clk: clk, kv: kv, sk: "sk_test_x", currency: "gbp", readerID: "tmr_1", requestID: "att-1", amount: 1250, start: clk.t}
		c.run()
		first, created := -1, -1
		for i, call := range api.calls {
			if call == cancel && first < 0 {
				first = i
			}
			if (call == "POST /v1/payment_intents" || strings.HasSuffix(call, "/process_payment_intent")) && created < 0 {
				created = i
			}
		}
		if first < 0 || cancelled != (created > first) || !cancelled && created >= 0 {
			t.Errorf("cancelled %v: %v", cancelled, api.calls)
		}
	}
}
