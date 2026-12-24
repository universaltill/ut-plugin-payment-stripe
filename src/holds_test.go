package main

import (
	"strings"
	"testing"
	"time"
)

// Pre-authorisation and capture (ut-docs#8563) against capWire, a loopback
// built from Stripe's documented API, never against Stripe.

func at(t *testing.T, unix int64) {
	t.Helper()
	old := nowFn
	nowFn = func() time.Time { return time.Unix(unix, 0) }
	t.Cleanup(func() { nowFn = old })
}

func TestHoldAuthorisesAndLeavesTheMoneyHeld(t *testing.T) {
	w, c := capWorld(t, func(c *terminalCharger) { c.hold = true })
	w.tipEnabled, w.tipPicked = true, 150
	out := c.run()
	if !out.approved || !out.held || out.authCode != "pi_1" || out.tip != 0 {
		t.Fatalf("outcome %+v", out)
	}
	if w.count("POST", "/capture") != 0 || w.pis["pi_1"].Status != "requires_capture" {
		t.Fatalf("a hold must not be captured: %s", w.pis["pi_1"].Status)
	}
	req, _ := w.last("POST", "/v1/payment_intents")
	if req.form.Get("capture_method") != "manual" ||
		req.form.Get("payment_method_options[card_present][request_incremental_authorization_support]") != "true" {
		t.Fatalf("create form %v", req.form)
	}
	// The tip belongs to the final amount: no tip screen on a hold.
	proc, _ := w.last("POST", "/process_payment_intent")
	if proc.form.Get("process_config[skip_tipping]") != "true" {
		t.Fatalf("process form %v", proc.form)
	}
	// Stripe states no capture_before here: two days after the charge, and said so.
	if out.captureBefore != 1_700_000_000+2*24*3600 || !out.captureBeforeEstimated {
		t.Fatalf("capture_before %d estimated=%v", out.captureBefore, out.captureBeforeEstimated)
	}
}

// A retry of the same request finds the hold and answers it again; it never
// authorises a second one and never captures.
func TestHoldRetryReturnsTheSameHold(t *testing.T) {
	w, c := capWorld(t, func(c *terminalCharger) { c.hold = true })
	if out := c.run(); !out.held {
		t.Fatalf("%+v", out)
	}
	out := c.run()
	if !out.approved || !out.held || out.authCode != "pi_1" || len(w.pis) != 1 || w.count("POST", "/capture") != 0 {
		t.Fatalf("outcome %+v pis %d", out, len(w.pis))
	}
}

// Single-message cards (Interac, eftpos) are captured by Stripe at once even
// with capture_method=manual (docs: terminal/features/refunds): not a hold.
func TestHoldThatStripeCapturedIsReportedAsPaid(t *testing.T) {
	w, c := capWorld(t, func(c *terminalCharger) { c.hold = true })
	w.captureAnyway = true
	out := c.run()
	if !out.approved || out.held || out.captureBefore != 0 {
		t.Fatalf("outcome %+v", out)
	}
}

// Money that is only held is never reported as paid, also when the capture
// setting changed between the first try and the retry.
func TestARetryNeverReportsAnUncapturedPaymentAsPaid(t *testing.T) {
	w, c := capWorld(t, func(c *terminalCharger) { c.hold = true })
	c.run()
	c.hold = false
	out := c.run()
	if !out.approved || out.held || w.pis["pi_1"].Status != "succeeded" {
		t.Fatalf("outcome %+v, PaymentIntent %s", out, w.pis["pi_1"].Status)
	}
}

func TestHoldIsRefusedWhereItCannotBeKept(t *testing.T) {
	hold := eventPayload{Hold: true}
	for _, c := range []struct {
		ev     string
		p      eventPayload
		capsOn bool
		want   bool
	}{
		{"payment.stripe.authorize", hold, true, false},
		{"payment.stripe.authorize", hold, false, true}, // dark: must never become a charge
		{"payment.stripe_tap.authorize", hold, true, true},
		{"payment.stripe_tap.authorize", hold, false, true},
		{"payment.stripe.authorize", eventPayload{}, false, false},
		{"payment.stripe_tap.authorize", eventPayload{}, true, false},
	} {
		if got := holdRefused(c.ev, c.p, c.capsOn); got != c.want {
			t.Errorf("%s hold=%v caps=%v: refused=%v, want %v", c.ev, c.p.Hold, c.capsOn, got, c.want)
		}
	}
}

func TestApprovedAnswerSaysHeldNotPaid(t *testing.T) {
	m := approvedFields(1250, "gbp", outcome{approved: true, authCode: "pi_1", held: true, captureBefore: 1_700_172_800, captureBeforeEstimated: true})
	if m["outcome"] != "approved" || m["held"] != true || m["expires_at"] != "2023-11-16T22:13:20Z" || m["expires_at_estimated"] != true {
		t.Fatalf("%v", m)
	}
	m = approvedFields(1250, "gbp", outcome{approved: true, authCode: "pi_1"})
	for _, k := range []string{"held", "expires_at", "expires_at_estimated", "tip_amount", "receipt_text"} {
		if _, ok := m[k]; ok {
			t.Errorf("an ordinary approval must not carry %s", k)
		}
	}
}

func TestCaptureFullAndPartial(t *testing.T) {
	for _, amount := range []int64{1250, 1000} {
		w, api := hookWorld(t)
		paidPI(t, w, "manual")
		m := answerMap(t, captureAnswer(api, eventPayload{TransactionRef: "pi_9", Amount: amount, Currency: "GBP"}))
		if m["ok"] != true || m["status"] != "succeeded" || m["captured_amount"] != float64(amount) {
			t.Fatalf("%v", m)
		}
		req, _ := w.last("POST", "/capture")
		if w.pis["pi_9"].Received != amount || req.idem == "" {
			t.Fatalf("captured %d idem %q", w.pis["pi_9"].Received, req.idem)
		}
	}
}

func TestCaptureKeyFollowsTheRequest(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "manual")
	captureAnswer(api, eventPayload{TransactionRef: "pi_9", Amount: 1000, EventID: "evt-3"})
	req, _ := w.last("POST", "/capture")
	if req.idem != "ut-cap-pi_9-1000-evt-3" || req.form.Get("amount_to_capture") != "1000" {
		t.Fatalf("idem %q form %v", req.idem, req.form)
	}
}

func TestCaptureRefusesBeforeAnyMoneyCall(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "manual")
	for name, c := range map[string]struct {
		p    eventPayload
		want string
	}{
		"no amount": {eventPayload{TransactionRef: "pi_9"}, "invalid_amount"}, // never "take everything" by omission
		"negative":  {eventPayload{TransactionRef: "pi_9", Amount: -1}, "invalid_amount"},
		"more than held (Stripe would try to charge more)": {eventPayload{TransactionRef: "pi_9", Amount: 1251}, "still_held"},
		"other currency": {eventPayload{TransactionRef: "pi_9", Amount: 1000, Currency: "eur"}, "still_held"},
		"bad ref":        {eventPayload{TransactionRef: "x", Amount: 1000}, "invalid_transaction_ref"},
		"unknown ref":    {eventPayload{TransactionRef: "pi_404", Amount: 1000}, "not_found"},
	} {
		if m := answerMap(t, captureAnswer(api, c.p)); m["ok"] != false || m["error"] != c.want {
			t.Errorf("%s: %v, want %s", name, m, c.want)
		}
	}
	if n := w.count("POST", ""); n != 0 {
		t.Fatalf("%d POST calls made", n)
	}
}

func TestCaptureOfACapturedPaymentIsNotASecondCapture(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "automatic")
	if m := answerMap(t, captureAnswer(api, eventPayload{TransactionRef: "pi_9", Amount: 1250})); m["ok"] != true || m["captured_amount"] != float64(1250) {
		t.Fatalf("same amount: %v", m)
	}
	if m := answerMap(t, captureAnswer(api, eventPayload{TransactionRef: "pi_9", Amount: 900})); m["ok"] != false || m["error"] != "already_captured" || m["captured_amount"] != float64(1250) {
		t.Fatalf("other amount: %v", m)
	}
	if w.count("POST", "") != 0 {
		t.Fatal("no capture may be sent")
	}
}

func TestCaptureRefusedByStripeKeepsTheHold(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "manual")
	w.refuseCap = true
	m := answerMap(t, captureAnswer(api, eventPayload{TransactionRef: "pi_9", Amount: 1250}))
	if m["ok"] != false || m["error"] != "still_held" || m["status"] != "requires_capture" {
		t.Fatalf("%v", m)
	}
	if w.count("POST", "/cancel") != 0 {
		t.Fatal("the capture hook must not cancel the hold")
	}
}

func TestCaptureLostAnswer(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "manual")
	// Stripe captured, the answer was lost: the read back shows it.
	m := answerMap(t, captureAnswer(lossyAPI{inner: api, suffix: "/capture"}, eventPayload{TransactionRef: "pi_9", Amount: 1000}))
	if m["ok"] != true || m["captured_amount"] != float64(1000) {
		t.Fatalf("%v", m)
	}
	// Nothing seen yet: it may still arrive, so unknown, never failed.
	paidPI(t, w, "manual")
	m = answerMap(t, captureAnswer(lossyAPI{inner: api, suffix: "/capture", drop: true}, eventPayload{TransactionRef: "pi_9", Amount: 1000}))
	if m["ok"] != false || m["error"] != "outcome_unknown" {
		t.Fatalf("%v", m)
	}
	// A Stripe 5xx is indeterminate too.
	w.failCapture = true
	m = answerMap(t, captureAnswer(api, eventPayload{TransactionRef: "pi_9", Amount: 1000}))
	if m["error"] != "outcome_unknown" {
		t.Fatalf("5xx: %v", m)
	}
}

// blindAfterPost answers GETs only until the first POST was made.
type blindAfterPost struct {
	inner stripeAPI
	blind *bool
}

func (b blindAfterPost) call(method, path, form, idem string) ([]byte, int, bool) {
	if method == "GET" && *b.blind {
		return nil, 0, false
	}
	if method == "POST" {
		*b.blind = true
	}
	return b.inner.call(method, path, form, idem)
}

func TestMoneyHooksThatCannotReadTheResultAreUnknown(t *testing.T) {
	for name, f := range map[string]func(stripeAPI) []byte{
		"capture": func(a stripeAPI) []byte { return captureAnswer(a, eventPayload{TransactionRef: "pi_9", Amount: 1250}) },
		"release": func(a stripeAPI) []byte { return releaseAnswer(a, eventPayload{TransactionRef: "pi_9"}) },
		"increment": func(a stripeAPI) []byte {
			return incrementAnswer(a, eventPayload{TransactionRef: "pi_9", Amount: 1500})
		},
	} {
		w, api := hookWorld(t)
		paidPI(t, w, "manual")
		w.pis["pi_9"].Incremental = true
		blind := false
		if m := answerMap(t, f(blindAfterPost{api, &blind})); m["ok"] != false || m["error"] != "outcome_unknown" {
			t.Errorf("%s: %v", name, m)
		}
	}
}

func TestReleaseCancelsAHold(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "manual")
	m := answerMap(t, releaseAnswer(api, eventPayload{TransactionRef: "pi_9", EventID: "evt-4"}))
	if m["ok"] != true || m["status"] != "canceled" || w.pis["pi_9"].Status != "canceled" {
		t.Fatalf("%v", m)
	}
	req, _ := w.last("POST", "/cancel")
	if req.idem != "ut-rel-pi_9-evt-4" {
		t.Fatalf("idem %q", req.idem)
	}
	// Again: already released, no second call.
	if m := answerMap(t, releaseAnswer(api, eventPayload{TransactionRef: "pi_9"})); m["ok"] != true || w.count("POST", "/cancel") != 1 {
		t.Fatalf("%v", m)
	}
}

func TestReleaseNeverTouchesACapturedPayment(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "automatic")
	m := answerMap(t, releaseAnswer(api, eventPayload{TransactionRef: "pi_9"}))
	if m["ok"] != false || m["error"] != "not_held" || m["status"] != "succeeded" || w.count("POST", "/cancel") != 0 {
		t.Fatalf("%v", m)
	}
}

func TestReleaseThatStripeDidNotConfirmIsUnknown(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "manual")
	w.failCancel = true
	if m := answerMap(t, releaseAnswer(api, eventPayload{TransactionRef: "pi_9"})); m["error"] != "outcome_unknown" {
		t.Fatalf("%v", m)
	}
}

func TestHoldStatusWarnsBeforeItEnds(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "manual")
	w.pis["pi_9"].CaptureBefore = 1_700_100_000
	at(t, 1_700_000_000)
	m := answerMap(t, holdStatusAnswer(api, eventPayload{TransactionRef: "pi_9"}))
	if m["ok"] != true || m["held"] != true || m["held_amount"] != float64(1250) || m["expires_at"] != "2023-11-16T02:00:00Z" ||
		m["expires_at_estimated"] != false || m["seconds_left"] != float64(100_000) || m["expires_soon"] != false || m["currency"] != "gbp" {
		t.Fatalf("%v", m)
	}
	at(t, 1_700_100_000-3600)
	if m := answerMap(t, holdStatusAnswer(api, eventPayload{TransactionRef: "pi_9"})); m["expires_soon"] != true || m["seconds_left"] != float64(3600) {
		t.Fatalf("%v", m)
	}
	// Without Stripe's time: two days from the charge, marked as an estimate.
	w.pis["pi_9"].CaptureBefore = 0
	if m := answerMap(t, holdStatusAnswer(api, eventPayload{TransactionRef: "pi_9"})); m["expires_at"] != "2023-11-16T22:13:20Z" || m["expires_at_estimated"] != true {
		t.Fatalf("%v", m)
	}
	// Stripe ended it: not held, no warning.
	w.pis["pi_9"].Status = "canceled"
	if m := answerMap(t, holdStatusAnswer(api, eventPayload{TransactionRef: "pi_9"})); m["held"] != false || m["status"] != "canceled" || m["expires_soon"] != false {
		t.Fatalf("%v", m)
	}
	if w.count("POST", "") != 0 {
		t.Fatal("status is read-only")
	}
}

func TestIncrementRaisesTheHold(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "manual")
	w.pis["pi_9"].Incremental = true
	m := answerMap(t, incrementAnswer(api, eventPayload{TransactionRef: "pi_9", Amount: 2000, Currency: "gbp", EventID: "evt-5"}))
	if m["ok"] != true || m["held_amount"] != float64(2000) {
		t.Fatalf("%v", m)
	}
	req, _ := w.last("POST", "/increment_authorization")
	if req.form.Get("amount") != "2000" || req.idem != "ut-inc-pi_9-2000-evt-5" {
		t.Fatalf("form %v idem %q", req.form, req.idem)
	}
	// The same request again: the hold already stands at that amount.
	if m := answerMap(t, incrementAnswer(api, eventPayload{TransactionRef: "pi_9", Amount: 2000, EventID: "evt-5"})); m["ok"] != true || w.count("POST", "") != 1 {
		t.Fatalf("%v", m)
	}
}

func TestIncrementRefusals(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "manual")
	if m := answerMap(t, incrementAnswer(api, eventPayload{TransactionRef: "pi_9", Amount: 2000})); m["error"] != "increment_not_supported" {
		t.Fatalf("card that does not allow it: %v", m)
	}
	w.pis["pi_9"].Incremental = true
	if m := answerMap(t, incrementAnswer(api, eventPayload{TransactionRef: "pi_9", Amount: 1000})); m["error"] != "invalid_amount" {
		t.Fatalf("not higher: %v", m)
	}
	if m := answerMap(t, incrementAnswer(api, eventPayload{TransactionRef: "pi_9", Amount: 2000, Currency: "eur"})); m["error"] != "currency_mismatch" {
		t.Fatalf("%v", m)
	}
	if w.count("POST", "") != 0 {
		t.Fatal("no call may be made")
	}
	w.declineIncr = true
	m := answerMap(t, incrementAnswer(api, eventPayload{TransactionRef: "pi_9", Amount: 2000}))
	if m["error"] != "card_declined" || m["held_amount"] != float64(1250) {
		t.Fatalf("a declined increment keeps the old hold: %v", m)
	}
	w.declineIncr = false
	if m := answerMap(t, incrementAnswer(lossyAPI{inner: api, suffix: "/increment_authorization", drop: true}, eventPayload{TransactionRef: "pi_9", Amount: 2000})); m["error"] != "outcome_unknown" {
		t.Fatalf("%v", m)
	}
}

// Core reverses an approved leg with .refund + reversal. A hold cannot be
// refunded (nothing was captured), it is released.
func TestReversalOfAHoldReleasesIt(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "manual")
	p := eventPayload{Reversal: true, Amount: 1250, EventID: "reversal:evt", OriginalPayments: []origPayment{{TransactionRef: "pi_9", Amount: 1250}}}
	id, reason := refundSale(api, memKV{}, linkStore{blobs: newFakeBlobs()}, p)
	if reason != "" || id == "" || w.pis["pi_9"].Status != "canceled" {
		t.Fatalf("(%q,%q) PaymentIntent %s", id, reason, w.pis["pi_9"].Status)
	}
	// An ordinary refund never releases a hold behind the cashier's back.
	paidPI(t, w, "manual")
	p.Reversal = false
	if _, reason := refundSale(api, memKV{}, linkStore{blobs: newFakeBlobs()}, p); reason == "" || w.pis["pi_9"].Status != "requires_capture" {
		t.Fatalf("reason %q PaymentIntent %s", reason, w.pis["pi_9"].Status)
	}
}

// The contract's definitive codes (payment-provider-contract, section C): core
// closes a hold on hold_gone and may try again on still_held. Each is said only
// when Stripe's own state shows it.
func TestCaptureAndReleaseUseTheContractsDefinitiveCodes(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "manual")
	w.pis["pi_9"].Status = "canceled" // expired: Stripe cancels the PaymentIntent
	if m := answerMap(t, captureAnswer(api, eventPayload{TransactionRef: "pi_9", Amount: 1250})); m["ok"] != false || m["error"] != "hold_gone" {
		t.Errorf("capture of an expired hold: %v", m)
	}
	paidPI(t, w, "manual")
	w.refuseRel = true
	if m := answerMap(t, releaseAnswer(api, eventPayload{TransactionRef: "pi_9"})); m["ok"] != false || m["error"] != "still_held" {
		t.Errorf("release refused by Stripe, hold still there: %v", m)
	}
}

// The event id makes the request unique; Stripe takes at most 255 characters.
func TestLongEventIDsAreHashedIntoTheKey(t *testing.T) {
	a, b := idemKey("ut-cap", "pi_9", strings.Repeat("a", 300)+"1"), idemKey("ut-cap", "pi_9", strings.Repeat("a", 300)+"2")
	if len(a) > 255 || a == b || !strings.HasPrefix(a, "ut-cap-pi_9-") {
		t.Fatalf("%q %q", a, b)
	}
}

// refusingAPI answers a POST with a fixed HTTP status and does nothing.
type refusingAPI struct {
	inner  stripeAPI
	status int
}

func (a refusingAPI) call(method, path, form, idem string) ([]byte, int, bool) {
	if method == "POST" {
		return []byte(`{"error":{"code":"idempotency_key_in_use"}}`), a.status, true
	}
	return a.inner.call(method, path, form, idem)
}

// 409: the same request is still running elsewhere; 429: Stripe's lock or rate
// limit; the lock may be another capture of the same payment. Neither says the hold will still be there in a moment.
func TestAConflictIsNotADefinitiveRefusal(t *testing.T) {
	for _, status := range []int{409, 429} {
		w, api := hookWorld(t)
		paidPI(t, w, "manual")
		w.pis["pi_9"].Incremental = true
		a := refusingAPI{api, status}
		for name, b := range map[string][]byte{
			"capture":   captureAnswer(a, eventPayload{TransactionRef: "pi_9", Amount: 1250}),
			"release":   releaseAnswer(a, eventPayload{TransactionRef: "pi_9"}),
			"increment": incrementAnswer(a, eventPayload{TransactionRef: "pi_9", Amount: 1500}),
		} {
			if m := answerMap(t, b); m["error"] != "outcome_unknown" {
				t.Errorf("%s %d: %v", name, status, m)
			}
		}
	}
}

// The release was sent and its result cannot be read: the reversal is unknown,
// not failed.
func TestReversalOfAHoldWithoutAnAnswerIsUnknown(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "manual")
	p := eventPayload{Reversal: true, Amount: 1250, EventID: "reversal:evt", OriginalPayments: []origPayment{{TransactionRef: "pi_9", Amount: 1250}}}
	if _, reason := refundSale(lossyAPI{inner: api, suffix: "/cancel", drop: true}, memKV{}, linkStore{blobs: newFakeBlobs()}, p); reason != "outcome_unknown" {
		t.Fatalf("reason %q", reason)
	}
}

// Stripe's documented expiry codes (docs.stripe.com/error-codes): the hold has
// ended even while the PaymentIntent still reads requires_capture.
func TestCaptureOfAnExpiredHoldIsNeverStillHeld(t *testing.T) {
	for _, code := range []string{"charge_expired_for_capture", "capture_charge_authorization_expired"} {
		w, api := hookWorld(t)
		paidPI(t, w, "manual")
		w.expired = code
		if m := answerMap(t, captureAnswer(api, eventPayload{TransactionRef: "pi_9", Amount: 1250})); m["error"] != "hold_gone" {
			t.Errorf("%s: %v", code, m)
		}
	}
}

// The refund call of a reversal got no clear answer: nothing else is sent, and
// the retry settles it.
func TestAnUnknownReversalDoesNotReleaseTheHoldYet(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "manual")
	p := eventPayload{Reversal: true, Amount: 1250, EventID: "reversal:evt", OriginalPayments: []origPayment{{TransactionRef: "pi_9", Amount: 1250}}}
	kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
	if _, reason := refundSale(lossyAPI{inner: api, suffix: "/refunds", drop: true}, kv, links, p); reason != "outcome_unknown" ||
		w.pis["pi_9"].Status != "requires_capture" || w.count("POST", "/cancel") != 0 {
		t.Fatalf("%q, PaymentIntent %s", reason, w.pis["pi_9"].Status)
	}
	if _, reason := refundSale(api, kv, links, p); reason != "" || w.pis["pi_9"].Status != "canceled" {
		t.Fatalf("retry: %q, PaymentIntent %s", reason, w.pis["pi_9"].Status)
	}
}
