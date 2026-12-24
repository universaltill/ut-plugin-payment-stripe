//go:build !wasip1

package main

import (
	"strings"
	"testing"
	"time"
)

// seqStripe answers by path prefix from a list (the last one repeats); the
// longest prefix wins.
type seqStripe struct {
	answers map[string][]oneAnswer
	used    map[string]int
	calls   []string
	before  func(method, path string)
}

func (s *seqStripe) call(m, p, _, _ string) ([]byte, int, bool) {
	if s.before != nil {
		s.before(m, p)
	}
	s.calls = append(s.calls, m+" "+p)
	best := ""
	for k := range s.answers {
		if strings.HasPrefix(m+" "+p, k) && len(k) > len(best) {
			best = k
		}
	}
	list, ok := s.answers[best]
	if !ok {
		return nil, 0, false
	}
	if s.used == nil {
		s.used = map[string]int{}
	}
	i := min(s.used[best], len(list)-1)
	s.used[best]++
	a := list[i]
	if a.status < 0 {
		return nil, 0, false
	}
	return []byte(a.body), a.status, true
}

const (
	waiting   = `{"id":"pi_1","status":"requires_payment_method"}`
	refusedPI = `{"error":{"code":"payment_intent_unexpected_state"}}`
)

// A cancel came, but the payment had already gone through, or Stripe does not
// say: never "cancelled".
func TestACancelNeverHidesAPaymentOrAnUnknown(t *testing.T) {
	for _, c := range []struct {
		name   string
		reads  []oneAnswer // GET of the PaymentIntent, in order
		cancel oneAnswer
		early  bool // the cancel was written before the payment call stored its payment
		want   outcome
	}{
		{"at the reader, then paid", []oneAnswer{{200, waiting}, {200, waiting}, {200, paidBody}}, oneAnswer{400, refusedPI}, false, outcome{approved: true}},
		{"at the reader, not known", []oneAnswer{{200, waiting}, {200, waiting}, {500, "{}"}}, oneAnswer{500, "{}"}, false, outcome{reason: errOutcomeUnknown}},
		{"before the reader, the same key gave a paid payment", []oneAnswer{{200, paidBody}}, oneAnswer{400, refusedPI}, true, outcome{approved: true}},
		{"before the reader, not known", []oneAnswer{{500, "{}"}}, oneAnswer{-1, ""}, true, outcome{reason: errOutcomeUnknown}},
	} {
		clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
		kv := memKV{}
		api := &seqStripe{answers: map[string][]oneAnswer{
			"POST /v1/payment_intents": {{200, `{"id":"pi_1"}`}}, "POST /v1/payment_intents/pi_1/cancel": {c.cancel},
			getPI: c.reads, "POST /v1/terminal": {{200, "{}"}}, "GET /v1/terminal": {{200, `{"action":{"status":"in_progress"}}`}}}}
		if c.early {
			answerMap(t, cancelAnswer(nil, kv, eventPayload{AuthorizeRequestID: "att-1"}, clk.t))
		} else {
			reads := 0
			api.before = func(m, p string) {
				if m == "GET" && strings.HasPrefix(p, "/v1/payment_intents/") {
					if reads++; reads == 2 {
						answerMap(t, cancelAnswer(nil, kv, eventPayload{AuthorizeRequestID: "att-1"}, clk.t))
					}
				}
			}
		}
		ch := terminalCharger{api: api, clk: clk, kv: kv, sk: "sk_live_x", currency: "gbp", readerID: "tmr_1", requestID: "att-1", amount: 1250, start: clk.t}
		if out := ch.run(); out.approved != c.want.approved || out.reason != c.want.reason {
			t.Errorf("%s: %+v (calls %v)", c.name, out, api.calls)
		}
	}
}

// A cancel for another sale stops nothing here.
func TestACancelForAnotherRequestStopsNothing(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	kv := memKV{}
	answerMap(t, cancelAnswer(nil, kv, eventPayload{AuthorizeRequestID: "att-2"}, clk.t))
	f := newFakeStripe(clk)
	f.tapAt = 2 * time.Second
	c := newCharger(f, kv, "att-1")
	if out := run(t, c, clk); !out.approved {
		t.Errorf("%+v", out)
	}
}

// The cancel belongs to one try of the request. The cancelled try ends; the
// next Pay of the same request id, in the same second, is a new try.
func TestACancelBelongsToOneTry(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	kv := memKV{}
	answerMap(t, cancelAnswer(nil, kv, eventPayload{AuthorizeRequestID: "att-1"}, clk.t))
	api := &oneStripe{answers: map[string]oneAnswer{
		"POST /v1/payment_intents": {200, `{"id":"pi_1"}`}, "POST /v1/payment_intents/pi_1/cancel": {200, `{"status":"canceled"}`}, getPI: {200, `{"id":"pi_1","status":"canceled"}`}}}
	first := terminalCharger{api: api, clk: clk, kv: kv, sk: "sk_live_x", currency: "gbp", readerID: "tmr_1", requestID: "att-1", amount: 1250, start: clk.t}
	if out := first.run(); out.reason != declineCancelled {
		t.Fatalf("first try: %+v", out)
	}
	f := newFakeStripe(clk)
	f.tapAt = time.Second
	second := newCharger(f, kv, "att-1")
	second.start = clk.t
	if out := second.run(); !out.approved {
		t.Errorf("second try: %+v", out)
	}
}

// A late cancel must not release a hold that was approved, nor touch a payment
// that went through: Stripe honours a cancel on requires_capture.
func TestALateCancelLeavesAnApprovedHoldAlone(t *testing.T) {
	for name, c := range map[string]struct {
		pi     oneAnswer
		cancel bool
	}{
		"held":             {oneAnswer{200, `{"id":"pi_1","status":"requires_capture"}`}, false},
		"paid":             {oneAnswer{200, paidBody}, false},
		"cannot be read":   {oneAnswer{500, "{}"}, false},
		"still collecting": {oneAnswer{200, waiting}, true},
	} {
		kv := memKV{}
		_ = putAttempt(kv, attemptEntry{ID: "att-1", Ref: "pi_1", Reader: "tmr_1"})
		api := &oneStripe{answers: map[string]oneAnswer{getPI: c.pi, getReader: {200, `{"action":null}`}, "POST": {200, `{"status":"canceled"}`}}}
		answerMap(t, cancelAnswer(api, kv, eventPayload{AuthorizeRequestID: "att-1"}, time.Now()))
		if got := strings.Contains(strings.Join(api.calls, " "), "POST /v1/payment_intents/pi_1/cancel"); got != c.cancel {
			t.Errorf("%s: calls %v", name, api.calls)
		}
	}
}

func TestNotChargedNeedsARequestID(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	out := run(t, newCharger(newFakeStripe(clk), memKV{}, ""), clk)
	if out.reason != "reader_timeout" || out.notCharged {
		t.Errorf("%+v", out)
	}
	if m := answerMap(t, declineAnswer(1250, "gbp", errOutcomeUnknown, true)); m["not_charged"] != nil {
		t.Errorf("beside outcome_unknown: %v", m)
	}
}

// The till keeps the request id for the same basket after `cancelled` (universal-
// till internal/pos/service.go TenderAttemptID). A cancel through the hook during
// a later try (here the third, Seq 2) stops that try.
func TestACancelDuringALaterTryStopsIt(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	kv := memKV{}
	for try := 0; try < 2; try++ {
		if out := run(t, newCharger(newFakeStripe(clk), kv, "att-1"), clk); out.reason != "reader_timeout" {
			t.Fatalf("try %d: %+v", try, out)
		}
	}
	if e, _ := findAttempt(kv, "att-1"); e.Seq != 2 {
		t.Fatalf("record %+v", e)
	}
	f := newFakeStripe(clk)
	c := newCharger(f, kv, "att-1")
	c.start = clk.t
	polls := 0
	c.api = hookStripe{f, func(method, path string) {
		if method == "GET" && strings.HasPrefix(path, "/v1/payment_intents/") {
			if polls++; polls == 3 {
				answerMap(t, cancelAnswer(nil, kv, eventPayload{AuthorizeRequestID: "att-1"}, clk.t))
			}
		}
	}}
	if out := c.run(); out.reason != declineCancelled {
		t.Errorf("third try: %+v", out)
	}
}

// Cancel pressed while Pay again is still settling the earlier payment: it is
// meant for the payment about to start too.
func TestACancelWhileTheEarlierPaymentIsSettledStopsTheNextTry(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	kv := memKV{}
	_ = putAttempt(kv, attemptEntry{ID: "att-1", Ref: "pi_1", Reader: "tmr_1"})
	api := &seqStripe{answers: map[string][]oneAnswer{
		getPI: {{200, `{"id":"pi_1","status":"canceled"}`}}, "POST /v1/payment_intents": {{200, `{"id":"pi_2"}`}},
		"POST /v1/payment_intents/pi_2/cancel": {{200, `{"status":"canceled"}`}}, "POST /v1/terminal": {{200, "{}"}}}}
	asked := false
	api.before = func(m, p string) {
		if !asked && m == "GET" && p == "/v1/payment_intents/pi_1" {
			asked = true
			clk.sleep(time.Millisecond)
			answerMap(t, cancelAnswer(nil, kv, eventPayload{AuthorizeRequestID: "att-1"}, clk.t))
		}
	}
	c := terminalCharger{api: api, clk: clk, kv: kv, sk: "sk_live_x", currency: "gbp", readerID: "tmr_1", requestID: "att-1", amount: 1250, start: clk.t}
	if out := c.run(); out.reason != declineCancelled {
		t.Errorf("%+v (calls %v)", out, api.calls)
	}
	if strings.Contains(strings.Join(api.calls, " "), "process_payment_intent") {
		t.Errorf("sent to the reader: %v", api.calls)
	}
}

// Core's own cancel before Pay again (contract section A, case 3) comes before
// the new authorize starts: it does not stop the new try.
func TestACancelSentBeforePayAgainLeavesTheNewTryAlone(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	kv := memKV{}
	_ = putAttempt(kv, attemptEntry{ID: "att-1", Ref: "pi_old", Reader: "tmr_1"})
	answerMap(t, cancelAnswer(nil, kv, eventPayload{AuthorizeRequestID: "att-1"}, clk.t))
	clk.sleep(time.Second) // core asks .status once more, then the cashier taps Pay
	f := newFakeStripe(clk)
	f.tapAt = time.Second
	f.pis["pi_old"] = &fakePI{status: "canceled"}
	c := newCharger(f, kv, "att-1")
	c.start = clk.t
	if out := c.run(); !out.approved {
		t.Errorf("%+v", out)
	}
}
