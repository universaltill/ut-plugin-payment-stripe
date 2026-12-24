package main

import (
	"strings"
	"testing"
	"time"
)

// Capability tests for the charger (manual capture, on-reader tips, customer
// cancel, receipt email) against capWire, a loopback built from Stripe's
// documented server-driven Terminal API. See capfake_test.go.

func TestAutomaticCaptureStaysTheDefault(t *testing.T) {
	w, c := capWorld(t, nil)
	out := c.run()
	if !out.approved || out.tip != 0 {
		t.Fatalf("outcome %+v", out)
	}
	if got := w.count("POST", "/capture"); got != 0 {
		t.Fatalf("automatic capture must not call capture, got %d", got)
	}
	req, _ := w.last("POST", "/v1/payment_intents")
	if req.form.Get("capture_method") != "automatic" {
		t.Fatalf("capture_method %q", req.form.Get("capture_method"))
	}
}

func TestManualCaptureCapturesInsideTheCall(t *testing.T) {
	w, c := capWorld(t, func(c *terminalCharger) { c.manual = true })
	out := c.run()
	if !out.approved || out.authCode != "pi_1" {
		t.Fatalf("outcome %+v", out)
	}
	req, _ := w.last("POST", "/v1/payment_intents")
	if req.form.Get("capture_method") != "manual" {
		t.Fatalf("capture_method %q", req.form.Get("capture_method"))
	}
	if w.count("POST", "/capture") != 1 {
		t.Fatalf("capture calls %d", w.count("POST", "/capture"))
	}
	cap, _ := w.last("POST", "/capture")
	if cap.idem != "ut-cap-pi_1" {
		t.Fatalf("capture idempotency key %q", cap.idem)
	}
	if w.pis["pi_1"].Status != "succeeded" {
		t.Fatalf("PaymentIntent %s", w.pis["pi_1"].Status)
	}
}

func TestManualCaptureFailureReleasesTheHold(t *testing.T) {
	w, c := capWorld(t, func(c *terminalCharger) { c.manual = true })
	w.failCapture = true
	out := c.run()
	if out.approved || out.reason != "capture_failed" {
		t.Fatalf("outcome %+v", out)
	}
	if w.pis["pi_1"].Status != "canceled" {
		t.Fatalf("hold must be released, PaymentIntent is %s", w.pis["pi_1"].Status)
	}
}

func TestManualCaptureUnknownWhenHoldCannotBeReleased(t *testing.T) {
	w, c := capWorld(t, func(c *terminalCharger) { c.manual = true })
	w.failCapture, w.failCancel = true, true
	out := c.run()
	if out.approved || out.reason != "outcome_unknown" {
		t.Fatalf("a hold that may still be capturable is outcome_unknown, got %+v", out)
	}
}

func TestOnReaderTipIsReadBack(t *testing.T) {
	w, c := capWorld(t, nil)
	w.tipEnabled, w.tipPicked = true, 150
	out := c.run()
	if !out.approved || out.tip != 150 {
		t.Fatalf("outcome %+v", out)
	}
}

func TestOnReaderTipWithManualCapture(t *testing.T) {
	w, c := capWorld(t, func(c *terminalCharger) { c.manual = true })
	w.tipEnabled, w.tipPicked = true, 200
	out := c.run()
	if !out.approved || out.tip != 200 {
		t.Fatalf("outcome %+v", out)
	}
	if w.pis["pi_1"].Amount != 1450 || w.pis["pi_1"].Status != "succeeded" {
		t.Fatalf("PI %+v", w.pis["pi_1"])
	}
}

func TestZeroTipIsNoTip(t *testing.T) {
	w, c := capWorld(t, nil)
	w.tipEnabled, w.tipPicked = true, 0
	if out := c.run(); !out.approved || out.tip != 0 {
		t.Fatalf("outcome %+v", out)
	}
}

// Stripe's PaymentIntent total must equal sale + tip for a tip to be passed to
// the till; the card was charged either way, so the sale is still approved.
func TestTipForNeedsAConsistentTotal(t *testing.T) {
	cases := []struct {
		total, sale, tip, want int64
	}{
		{1150, 1000, 150, 150},
		{1000, 900, 150, 0},
		{1000, 1000, -5, 0},
		{1000, 1000, 0, 0},
	}
	for _, c := range cases {
		if got := tipFor(c.total, c.sale, c.tip); got != c.want {
			t.Errorf("tipFor(%d,%d,%d) = %d, want %d", c.total, c.sale, c.tip, got, c.want)
		}
	}
}

func TestSkipTippingSentWhenTipsAreOff(t *testing.T) {
	w, c := capWorld(t, func(c *terminalCharger) { c.tipOff = true })
	w.tipEnabled, w.tipPicked = true, 150
	out := c.run()
	if !out.approved || out.tip != 0 {
		t.Fatalf("outcome %+v", out)
	}
	req, _ := w.last("POST", "/process_payment_intent")
	if req.form.Get("process_config[skip_tipping]") != "true" {
		t.Fatalf("form %v", req.form)
	}
}

func TestNoProcessConfigByDefault(t *testing.T) {
	w, c := capWorld(t, nil)
	c.run()
	req, _ := w.last("POST", "/process_payment_intent")
	for k := range req.form {
		if strings.HasPrefix(k, "process_config") {
			t.Fatalf("unexpected %s", k)
		}
	}
}

func TestCustomerCancelButtonDeclinesCancelled(t *testing.T) {
	w, c := capWorld(t, func(c *terminalCharger) { c.customerCancel = true })
	w.cancelOnTap = true
	out := c.run()
	req, _ := w.last("POST", "/process_payment_intent")
	if req.form.Get("process_config[enable_customer_cancellation]") != "true" {
		t.Fatalf("form %v", req.form)
	}
	// The contract's code: the cashier reads "cancelled on the card machine,
	// nothing was charged" (payment-provider-contract, ut-docs#8740).
	if out.approved || out.reason != "cancelled" {
		t.Fatalf("outcome %+v", out)
	}
	if w.pis["pi_1"].Status != "canceled" {
		t.Fatalf("PaymentIntent %s", w.pis["pi_1"].Status)
	}
}

func TestReceiptEmailSentOnlyWhenValid(t *testing.T) {
	w, c := capWorld(t, func(c *terminalCharger) { c.receiptEmail = "buyer@example.com" })
	c.run()
	req, _ := w.last("POST", "/v1/payment_intents")
	if req.form.Get("receipt_email") != "buyer@example.com" {
		t.Fatalf("form %v", req.form)
	}
	for _, bad := range []string{"no-at-sign", "a@b", "x@y.com\r\nBcc: z@z.com", "a b@c.com", "a@b@c.com"} {
		if validReceiptEmail(bad) {
			t.Errorf("%q must be refused", bad)
		}
	}
	if !validReceiptEmail("buyer@example.com") {
		t.Error("plain address refused")
	}
}

// Manual capture never starts a call past hardDeadline: the host gate kills
// the call at 30 s, so a spent budget answers outcome_unknown (pending) and
// leaves the hold for the retry, which reads the PaymentIntent first.
func TestManualCaptureRespectsTheCallBudget(t *testing.T) {
	w, c := capWorld(t, func(c *terminalCharger) { c.manual = true })
	w.pis["pi_9"] = &capPI{ID: "pi_9", Status: "requires_capture", Capture: "manual", Currency: "gbp", Amount: 1250}
	c.start = c.clk.now().Add(-hardDeadline)
	o, done := c.captureHeld("pi_9")
	if !done || o.approved || o.reason != "outcome_unknown" {
		t.Fatalf("spent budget: outcome %+v done %v", o, done)
	}
	if n := len(w.reqs); n != 0 {
		t.Fatalf("spent budget must start no call, got %d", n)
	}
}

func TestManualCaptureReleaseRespectsTheCallBudget(t *testing.T) {
	w, c := capWorld(t, func(c *terminalCharger) { c.manual = true })
	w.failCapture = true
	w.pis["pi_9"] = &capPI{ID: "pi_9", Status: "requires_capture", Capture: "manual", Currency: "gbp", Amount: 1250}
	clk := c.clk.(*fakeClock)
	// Each call takes 1 s: status and capture fit, the status read after the
	// capture ends past the deadline, so the release (cancel) must not start.
	c.api = tickingAPI{inner: c.api, clk: clk, step: time.Second}
	c.start = clk.t.Add(-hardDeadline + 2500*time.Millisecond)
	o, _ := c.captureHeld("pi_9")
	if o.approved || o.reason != "outcome_unknown" {
		t.Fatalf("outcome %+v", o)
	}
	if got := w.count("POST", "/capture"); got != 1 {
		t.Fatalf("capture calls %d, want 1", got)
	}
	if got := w.count("POST", "/cancel"); got != 0 {
		t.Fatalf("no cancel may start past the deadline, got %d", got)
	}
}

// tickingAPI advances the fake clock by step on every call.
type tickingAPI struct {
	inner stripeAPI
	clk   *fakeClock
	step  time.Duration
}

func (a tickingAPI) call(method, path, form, idemKey string) ([]byte, int, bool) {
	b, st, ok := a.inner.call(method, path, form, idemKey)
	a.clk.t = a.clk.t.Add(a.step)
	return b, st, ok
}

// Only the cancel button on OUR payment counts, not a reader action left over
// from another one.
func TestCustomerCancelOfAnotherPaymentIsIgnored(t *testing.T) {
	w, c := capWorld(t, nil)
	w.readers["tmr_1"].Action = map[string]any{"type": "process_payment_intent", "status": "failed", "failure_code": "customer_canceled",
		"process_payment_intent": map[string]any{"payment_intent": "pi_other"}}
	if c.customerCancelled("pi_1") {
		t.Fatal("another payment was cancelled, not this one")
	}
	w.readers["tmr_1"].Action["process_payment_intent"] = map[string]any{"payment_intent": "pi_1"}
	if !c.customerCancelled("pi_1") {
		t.Fatal("our payment was cancelled")
	}
}

// One PaymentIntent goes to a reader once, under its own key: a lost answer
// can then be repeated without a second prompt.
func TestEachPaymentIsHandedToTheReaderOnceUnderItsOwnKey(t *testing.T) {
	w, c := capWorld(t, nil)
	w.noTap = true
	if out := c.run(); out.approved {
		t.Fatalf("%+v", out)
	}
	c.start = c.clk.now() // the cashier taps Pay again: the first payment is settled, a second one starts
	w.noTap = false
	if out := c.run(); !out.approved || out.authCode != "pi_2" {
		t.Fatalf("%+v", out)
	}
	c.start = c.clk.now() // and once more: already paid, nothing goes to the reader
	if out := c.run(); !out.approved || out.authCode != "pi_2" {
		t.Fatalf("%+v", out)
	}
	var got []string
	for _, r := range w.reqs {
		if strings.HasSuffix(r.path, "/process_payment_intent") {
			got = append(got, r.form.Get("payment_intent")+" "+r.idem)
		}
	}
	if len(got) != 2 || got[0] != "pi_1 ut-proc-pi_1" || got[1] != "pi_2 ut-proc-pi_2" {
		t.Fatalf("handed over: %q", got)
	}
}

// 409, 429, 5xx and a lost answer say nothing about the card: the capture is
// tried again before the customer's payment is given up.
func TestManualCaptureTriesAgainInsideTheBudget(t *testing.T) {
	for _, fails := range [][]int{{409}, {429}, {500}, {500, 409, 503}} {
		w, c := capWorld(t, func(c *terminalCharger) { c.manual = true })
		w.capFails = fails
		out := c.run()
		if !out.approved || w.pis["pi_1"].Status != "succeeded" || w.count("POST", "/v1/payment_intents/pi_1/cancel") != 0 {
			t.Errorf("%v: %+v, PaymentIntent %s", fails, out, w.pis["pi_1"].Status)
		}
	}
	// Stripe replays a stored 500 for the same key: the next try needs its own.
	w, c := capWorld(t, func(c *terminalCharger) { c.manual = true })
	w.capFails = []int{500}
	c.run()
	var keys []string
	for _, r := range w.reqs {
		if strings.HasSuffix(r.path, "/capture") {
			keys = append(keys, r.idem)
		}
	}
	if len(keys) != 2 || keys[0] == keys[1] {
		t.Fatalf("keys %q", keys)
	}
	// A definite refusal is not repeated.
	w, c = capWorld(t, func(c *terminalCharger) { c.manual = true })
	w.refuseCap = true
	if out := c.run(); out.reason != "capture_failed" || w.count("POST", "/capture") != 1 {
		t.Fatalf("%+v, %d captures", out, w.count("POST", "/capture"))
	}
}

// Stripe answered 5xx with an error body, but the reader may show our payment.
func TestReaderPromptIsStoppedAfterAStripe5xx(t *testing.T) {
	w, c := capWorld(t, nil)
	w.procFail = 500
	out := c.run()
	if out.approved || w.pis["pi_1"].Status != "canceled" || w.count("POST", "/cancel_action") != 1 {
		t.Fatalf("%+v, PaymentIntent %s, cancel_action %d", out, w.pis["pi_1"].Status, w.count("POST", "/cancel_action"))
	}
	// A definite refusal: the reader may be busy with another till's payment.
	w, c = capWorld(t, nil)
	w.procFail = 400
	if c.run(); w.count("POST", "/cancel_action") != 0 {
		t.Fatal("cancel_action after a definite refusal")
	}
}
