package main

import (
	"strings"
	"testing"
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

func TestCustomerCancelButtonDeclinesCustomerCanceled(t *testing.T) {
	w, c := capWorld(t, func(c *terminalCharger) { c.customerCancel = true })
	w.cancelOnTap = true
	out := c.run()
	req, _ := w.last("POST", "/process_payment_intent")
	if req.form.Get("process_config[enable_customer_cancellation]") != "true" {
		t.Fatalf("form %v", req.form)
	}
	if out.approved || out.reason != "customer_canceled" {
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
