package main

import "testing"

// Stripe's readable total of a payment, nothing pending, is what the till has
// booked (refunded_amount): no money is unexplained, so an older closed refund
// does not block, whatever it was. The till closes a refund as not_refunded also
// when it was made and is booked under another id.

// made500 is the shop after a refund evt-1 of 500 that was made with a lost
// answer, twenty minutes later.
func made500(t *testing.T, path string) *shop {
	t.Helper()
	s := shops(t)[path]
	s.lose(true)
	if reason := s.refund(askRefund("evt-1", 500, 0)); reason != "outcome_unknown" || s.paid() != 500 {
		t.Fatalf("setup %s: %q, paid %d", path, reason, s.paid())
	}
	at(t, closedAt+20*60)
	return s
}

func TestABookedTotalExplainsAnOlderRefund(t *testing.T) {
	for _, path := range []string{"direct", "broker"} {
		for _, amount := range []int64{500, 300, 700} {
			s := made500(t, path)
			for _, booked := range []int64{-1, 0, 499} { // not said, or Stripe shows more
				if reason := s.refund(askRefund("evt-2", amount, booked, "evt-1=not_refunded")); reason != "refund_not_sent" || s.paid() != 500 {
					t.Errorf("%s %d, booked %d: told %q, paid %d", path, amount, booked, reason, s.paid())
				}
			}
			if reason := s.refund(askRefund("evt-3", amount, 500, "evt-1=not_refunded")); reason != "" || s.paid() != 500+amount {
				t.Errorf("%s %d, all booked: told %q, paid %d", path, amount, reason, s.paid())
			}
			// The till sends the decision for 90 days.
			at(t, closedAt+40*day)
			if reason := s.refund(askRefund("evt-4", 20, 500, "evt-1=not_refunded")); reason != "refund_not_sent" {
				t.Errorf("%s %d, later, one not booked: told %q, paid %d", path, amount, reason, s.paid())
			}
			if reason := s.refund(askRefund("evt-5", 20, 500+amount, "evt-1=not_refunded")); reason != "" || s.paid() != 520+amount {
				t.Errorf("%s %d, later, all booked: told %q, paid %d", path, amount, reason, s.paid())
			}
		}
	}
}

// The till has booked more than Stripe shows: the two do not agree, so the made
// refund is not explained.
func TestMoreBookedThanStripeShowsBlocks(t *testing.T) {
	for _, closed := range [][]string{nil, {"evt-1=not_refunded"}} {
		s := made500(t, "direct")
		for _, booked := range []int64{501, 1000} {
			if reason := s.refund(askRefund("evt-2", 100, booked, closed...)); reason != "refund_not_sent" || s.paid() != 500 {
				t.Errorf("%q, booked %d: told %q, paid %d", closed, booked, reason, s.paid())
			}
		}
	}
}

// A refund that is pending at Stripe, or not finished, is not explained by a total.
func TestABookedTotalWithAPendingRefundBlocks(t *testing.T) {
	for _, status := range []string{"pending", "requires_action", "a_new_word", ""} {
		s := made500(t, "direct")
		s.mark(status)
		if reason := s.refund(askRefund("evt-2", 300, 500, "evt-1=not_refunded")); reason != "refund_not_sent" || s.paid() != 500 {
			t.Errorf("%q: told %q, paid %d", status, reason, s.paid())
		}
		s.mark("succeeded")
		if reason := s.refund(askRefund("evt-3", 300, 500, "evt-1=not_refunded")); reason != "" || s.paid() != 800 {
			t.Errorf("%q, then succeeded: told %q, paid %d", status, reason, s.paid())
		}
	}
	// Another refund of the payment is pending: also not all is settled.
	at(t, closedAt)
	api := newLedger(map[string]int64{"pi_A": 1250})
	kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
	refundSale(api, kv, links, askRefund("evt-0", 100, 0))
	api.script = []string{"lost"}
	refundSale(api, kv, links, askRefund("evt-1", 500, 100))
	at(t, closedAt+20*60)
	api.made[0]["status"] = "pending"
	if _, reason := refundSale(api, kv, links, askRefund("evt-2", 300, 600, "evt-1=not_refunded")); reason != "refund_not_sent" {
		t.Errorf("another one is pending: %q", reason)
	}
	api.made[0]["status"] = "succeeded"
	if _, reason := refundSale(api, kv, links, askRefund("evt-3", 300, 600, "evt-1=not_refunded")); reason != "" {
		t.Errorf("both done: %q", reason)
	}
}

// The older refund was on card A, the new one goes to card B.
func TestABookedTotalOnAnotherCardOfTheSale(t *testing.T) {
	setup := func() func(id string, bookedA int64) string {
		at(t, closedAt)
		api := newLedger(map[string]int64{"pi_A": 1250, "pi_B": 1250})
		kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
		links.blobs.put(marksSinceBlob, []byte("1"))
		api.script = []string{"lost"}
		refundSale(api, kv, links, askRefund("evt-1", 500, 0))
		at(t, closedAt+20*60)
		return func(id string, bookedA int64) string {
			p := onPI(askRefund(id, 300, 0, "evt-1=not_refunded"), "pi_B")
			if bookedA >= 0 { // a split: 100 to A, 200 to B
				a, b := askLeg("pi_A", 1250, 100), askLeg("pi_B", 1250, 200)
				zero := int64(0)
				a.RefundedAmount, b.RefundedAmount = &bookedA, &zero
				p.OriginalPayments = []origPayment{a, b}
			}
			_, reason := refundSale(api, kv, links, p)
			return reason
		}
	}
	ask := setup()
	for _, booked := range []int64{-1, 0, 499} { // -1: only card B is in the event
		if reason := ask("evt-2", booked); reason != "refund_not_sent" {
			t.Errorf("booked %d on card A: %q", booked, reason)
		}
	}
	if reason := ask("evt-3", 500); reason != "" {
		t.Errorf("a split, card A booked: %q", reason)
	}
	if reason := ask("evt-3", 500); reason != "" { // a repeat is answered from its own refund
		t.Errorf("again: %q", reason)
	}
}

// The older refund was a split, the till has booked one part of it.
func TestABookedTotalOfASplitCountsPerCard(t *testing.T) {
	at(t, closedAt)
	api := newLedger(map[string]int64{"pi_A": 1250, "pi_B": 1250})
	kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
	api.script = []string{"ok", "lost"}
	refundSale(api, kv, links, splitTap("evt-1", 500, 300))
	at(t, closedAt+20*60)
	ask := func(id string, a, b int64) string {
		p := splitTap(id, 50, 50, "evt-1=not_refunded")
		p.OriginalPayments[0].RefundedAmount, p.OriginalPayments[1].RefundedAmount = &a, &b
		_, reason := refundSale(api, kv, links, p)
		return reason
	}
	if reason := ask("evt-2", 500, 0); reason != "refund_not_sent" || api.refunded["pi_A"] != 500 {
		t.Errorf("one of two booked: %q, %v", reason, api.refunded)
	}
	if reason := ask("evt-3", 500, 300); reason != "" || api.refunded["pi_A"] != 550 || api.refunded["pi_B"] != 350 {
		t.Errorf("both booked: %q, %v", reason, api.refunded)
	}
}

// The older refund went by Tap to Pay, the new one is on the reader. The rows of
// a tap refund have no mark of ours, the shop's key sees their status.
func TestABookedTotalOfATapRefundOnTheReader(t *testing.T) {
	w := newTwoWays(t)
	w.b.lose = 1
	w.want("setup", w.tap(onTap("evt-1", 500)), "outcome_unknown", 0, 500)
	at(t, closedAt+20*60)
	ask := func(id string, booked int64, closed ...string) eventPayload {
		p := askRefund(id, 100, 0, closed...)
		p.OriginalPayments = append(p.OriginalPayments, origPayment{TransactionRef: "pi_B", Amount: 1250, RefundedAmount: &booked})
		return p
	}
	w.want("booked less", w.reader(ask("evt-2", 499, "evt-1=not_refunded")), "refund_not_sent", 0, 500)
	w.status = "pending"
	w.want("booked, but pending", w.reader(ask("evt-2", 500, "evt-1=not_refunded")), "refund_not_sent", 0, 500)
	w.status = ""
	w.want("booked", w.reader(ask("evt-3", 500, "evt-1=not_refunded")), "", 100, 500)

	// Pending, but it is not the older one: the total did not grow.
	w = newTwoWays(t)
	w.b.paid["pi_B"] = 200
	w.b.drop = 1
	w.want("setup", w.tap(onTap("evt-1", 500)), "outcome_unknown", 0, 200)
	at(t, closedAt+20*60)
	w.status = "pending"
	w.want("another one is pending", w.reader(ask("evt-2", 200, "evt-1=not_refunded")), "", 100, 200)
}

// Without a decision an equal total was enough before, also with a pending
// refund: unchanged.
func TestABookedTotalWithoutADecision(t *testing.T) {
	s := made500(t, "direct")
	s.mark("pending")
	if reason := s.refund(askRefund("evt-2", 300, 500)); reason != "" || s.paid() != 800 {
		t.Errorf("reader: told %q, paid %d", reason, s.paid())
	}
	w := newTwoWays(t)
	w.b.lose = 1
	w.want("setup", w.tap(onTap("evt-1", 500)), "outcome_unknown", 0, 500)
	at(t, closedAt+20*60)
	w.status = "pending"
	p, booked := askRefund("evt-2", 100, 0), int64(500)
	p.OriginalPayments = append(p.OriginalPayments, origPayment{TransactionRef: "pi_B", Amount: 1250, RefundedAmount: &booked})
	w.want("tap", w.reader(p), "", 100, 500)
}
