package main

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// One sale paid by the card reader (pi_A, the shop's own key) and by Tap to Pay
// (pi_B, through the cloud): the two refund paths share the records.

type twoWays struct {
	t      *testing.T
	api    *ledgerStripe
	b      *legBroker
	blobs  *fakeBlobs
	kv     memKV
	sees   string // what the shop's key sees of the tap payment: "" all, "nolist" (no list of refunds), "none" (another account), "empty" (a list, no payment)
	named  bool   // the till lets the plugin read a payment by its name
	reads  int    // GETs of the shop's key
	status string // of the tap refunds in Stripe's list
}

func newTwoWays(t *testing.T) *twoWays {
	at(t, closedAt)
	w := &twoWays{t: t, api: newLedger(map[string]int64{"pi_A": 1250, "pi_C": 1250}), b: newLegBroker(), blobs: newFakeBlobs(), kv: memKV{}}
	w.blobs.put(marksSinceBlob, []byte("1")) // no look for unmarked refunds
	return w
}

func (w *twoWays) call(method, path, form, idem string) ([]byte, int, bool) {
	if method != "GET" {
		return w.api.call(method, path, form, idem)
	}
	w.reads++
	u, _ := url.Parse(path)
	if pi, one := strings.CutPrefix(u.Path, "/v1/payment_intents/"); one {
		if w.sees != "" && w.sees != "nolist" && pi == "pi_B" {
			return []byte(`{"error":{"code":"resource_missing"}}`), 404, true
		}
		return fmt.Appendf(nil, `{"id":%q,"status":"succeeded"}`, pi), 200, true
	}
	if u.Query().Get("payment_intent") != "pi_B" {
		return w.api.call(method, path, form, idem)
	}
	switch {
	case w.sees == "nolist":
		return []byte(`{"error":{"type":"api_error"}}`), 500, true
	case w.sees == "none":
		return []byte(`{"error":{"code":"resource_missing"}}`), 404, true
	case w.sees == "empty" || w.b.paid["pi_B"] == 0:
		return []byte(`{"data":[],"has_more":false}`), 200, true
	}
	return fmt.Appendf(nil, `{"data":[{"id":"re_tap","amount":%d,"status":%q,"metadata":{"ut_refund_key":"rk"}}],"has_more":false}`,
		w.b.paid["pi_B"], firstNonEmpty(w.status, "succeeded")), 200, true
}

// tapRequest and providerCall: the broker, which may answer about pi_A by name.
func (w *twoWays) tapRequest() ([]byte, int32) { return w.b.tapRequest() }
func (w *twoWays) providerCall(p, op string, body []byte) ([]byte, int32) {
	if w.named && op == "session_status" && strings.Contains(string(body), `"pi_A"`) {
		return fmt.Appendf(nil, `{"id":"pi_A","status":"succeeded","refunded_minor":%d}`, w.api.refunded["pi_A"]), 1
	}
	return w.b.providerCall(p, op, body)
}

func (w *twoWays) reader(p eventPayload) string {
	_, reason := refundSale(w, w.kv, linkStore{blobs: w.blobs}, p)
	return reason
}

func (w *twoWays) tap(p eventPayload) string {
	w.b.id, w.b.next, w.b.pis = p.EventID, 0, nil
	for _, o := range p.OriginalPayments {
		w.b.pis = append(w.b.pis, o.TransactionRef)
	}
	_, reason := tapRefund(w, refundBook{kv: w.kv, blobs: w.blobs}, p)
	return reason
}

func onTap(id string, amount int64, closed ...string) eventPayload {
	return onPI(askRefund(id, amount, -1, closed...), "pi_B")
}

func (w *twoWays) want(what, got, want string, onReader, onTap int64) {
	w.t.Helper()
	if got != want || w.api.refunded["pi_A"] != onReader || w.b.paid["pi_B"] != onTap {
		w.t.Errorf("%s: told %q, paid %d on the reader and %d by tap, want %q, %d and %d", what, got, w.api.refunded["pi_A"], w.b.paid["pi_B"], want, onReader, onTap)
	}
}

// 500 made by the reader with a lost answer, "Mark as handled", 500 by tap.
func TestAnOpenReaderRefundStopsATapRefundOfTheSale(t *testing.T) {
	for _, named := range []bool{false, true} {
		w := newTwoWays(t)
		w.named = named
		w.api.script = []string{"lost"}
		w.want("setup", w.reader(askRefund("evt-1", 500, -1)), "outcome_unknown", 500, 0)
		for _, now := range []int64{closedAt + 60, closedAt + 20*60, closedAt + 10*day} {
			at(t, now)
			w.want("made", w.tap(onTap("evt-2", 500)), "refund_not_sent", 500, 0)
		}
		w.want("made, then the reader again", w.reader(askRefund("evt-3", 100, -1)), "refund_not_sent", 500, 0)
		w.want("made, not refunded", w.tap(onTap("evt-4", 500, "evt-1=not_refunded")), "refund_not_sent", 500, 0)
		w.want("another sale", w.tap(ofSale(onTap("evt-5", 10), "sale-2")), "", 500, 10)
		w.want("booked by the till", w.tap(onTap("evt-6", 500, "evt-1=refunded")), "", 500, 510)

		w = newTwoWays(t)
		w.named = named
		w.api.script = []string{"drop"}
		w.want("setup", w.reader(askRefund("evt-1", 500, -1)), "outcome_unknown", 0, 0)
		at(t, closedAt+60)
		w.want("not made, too early", w.tap(onTap("evt-2", 500)), "refund_not_sent", 0, 0)
		at(t, closedAt+20*60)
		if named { // Stripe shows it
			w.want("not made", w.tap(onTap("evt-2", 500)), "", 0, 500)
			continue
		}
		w.want("not made, not readable", w.tap(onTap("evt-2", 500)), "refund_not_sent", 0, 0)
		w.want("a refund on the reader clears it", w.reader(askRefund("evt-3", 100, -1)), "", 100, 0)
		w.want("then by tap", w.tap(onTap("evt-4", 500)), "", 100, 500)
	}
}

// 500 made by tap with a lost answer, "Mark as handled", 500 on the reader.
func TestAnOpenTapRefundStopsAReaderRefundOfTheSale(t *testing.T) {
	w := newTwoWays(t)
	w.b.lose = 1
	w.want("setup", w.tap(onTap("evt-1", 500)), "outcome_unknown", 0, 500)
	for _, now := range []int64{closedAt + 60, closedAt + 20*60, closedAt + 10*day} {
		at(t, now)
		for _, w.sees = range []string{"none", "nolist", "empty", ""} { // "": the list shows it
			w.want("made, "+w.sees, w.reader(askRefund("evt-2", 500, -1)), "refund_not_sent", 0, 500)
			w.want("made, not refunded, "+w.sees, w.reader(askRefund("evt-2", 500, -1, "evt-1=not_refunded")), "refund_not_sent", 0, 500)
		}
	}
	w.status = "pending"
	w.want("pending", w.reader(askRefund("evt-2", 500, -1)), "refund_not_sent", 0, 500)
	w.status = "requires_action"
	w.want("not finished", w.reader(askRefund("evt-2", 500, -1)), "refund_not_sent", 0, 500)
	w.want("another sale", w.reader(ofSale(onPI(askRefund("evt-3", 10, -1), "pi_C"), "sale-2")), "", 0, 500)
	w.want("booked by the till", w.reader(askRefund("evt-4", 500, -1, "evt-1=refunded")), "", 500, 500)

	for _, sees := range []string{"", "none", "nolist", "empty"} {
		w = newTwoWays(t)
		w.sees = sees
		w.b.drop = 1
		w.want("setup", w.tap(onTap("evt-1", 500)), "outcome_unknown", 0, 0)
		at(t, closedAt+60)
		w.want("not made, too early", w.reader(askRefund("evt-2", 500, -1)), "refund_not_sent", 0, 0)
		at(t, closedAt+20*60)
		if sees == "" { // Stripe shows that nothing went back
			w.want("not made", w.reader(askRefund("evt-2", 500, -1)), "", 500, 0)
			if open, _ := (refundBook{kv: w.kv, blobs: w.blobs}).isOpen("evt-1"); open {
				t.Error("still open")
			}
			w.want("and by tap", w.tap(onTap("evt-3", 100)), "", 500, 100)
			continue
		}
		w.want("not made, not readable: "+sees, w.reader(askRefund("evt-2", 500, -1)), "refund_not_sent", 0, 0)
		w.want("a tap refund clears it", w.tap(onTap("evt-3", 100)), "", 0, 100)
		w.want("then the reader", w.reader(askRefund("evt-4", 500, -1)), "", 500, 100)
	}
}

// Money that was there before the tap refund is not its money, and what the till
// has booked is known.
func TestATapRefundIsJudgedByItsOwnTotals(t *testing.T) {
	w := newTwoWays(t)
	w.b.paid["pi_B"] = 200
	w.b.drop = 1
	w.want("setup", w.tap(onTap("evt-1", 500)), "outcome_unknown", 0, 200)
	at(t, closedAt+20*60)
	w.want("the total did not grow", w.reader(askRefund("evt-2", 100, -1)), "", 100, 200)
	w.b.paid["pi_B"] = 700 // it turns up after all: only a decision makes the plugin look again
	w.want("shown as not made before", w.reader(askRefund("evt-3", 100, -1)), "", 200, 700)

	w = newTwoWays(t)
	w.b.lose = 1
	w.want("setup", w.tap(onTap("evt-1", 500)), "outcome_unknown", 0, 500)
	at(t, closedAt+20*60)
	booked := func(n int64) eventPayload {
		p := askRefund("evt-2", 100, -1)
		p.OriginalPayments = append(p.OriginalPayments, origPayment{TransactionRef: "pi_B", Amount: 50, RefundedAmount: &n})
		return p
	}
	if p := booked(499); p.booked("pi_B") != 499 {
		t.Fatal("setup")
	}
	w.want("booked less", w.reader(booked(499)), "refund_not_sent", 0, 500)
	w.want("booked", w.reader(booked(500)), "", 100, 500)
}

// Stripe took the tap refund and it failed: the money did not go back.
func TestAFailedTapRefundIsOver(t *testing.T) {
	w := newTwoWays(t)
	w.b.lose = 1
	w.want("setup", w.tap(onTap("evt-1", 500)), "outcome_unknown", 0, 500)
	w.status = "failed"
	at(t, closedAt+20*60)
	w.want("failed", w.reader(askRefund("evt-2", 500, -1)), "", 500, 500)
}

// Of an older tap refund of two cards one was cleared before.
func TestAnOlderSplitTapRefundBeforeAReaderRefund(t *testing.T) {
	w := newTwoWays(t)
	book := refundBook{kv: w.kv, blobs: w.blobs}
	rec := openRefund{ID: "evt-1", Sale: "sale-1", Broker: true, Sent: true, PIs: []string{"pi_B", "pi_C"}, Clear: []string{"pi_B"}, At: closedAt - day}
	book.write(rec)
	w.b.paid["pi_B"] = 100 // a later one
	booked := askRefund("evt-2", 50, -1, "evt-1=not_refunded")
	n := int64(0)
	booked.OriginalPayments = append(booked.OriginalPayments, origPayment{TransactionRef: "pi_B", Amount: 40, RefundedAmount: &n})
	w.want("not refunded, and money that is not booked", w.reader(booked), "refund_not_sent", 0, 100)
	w.want("the other card shows nothing", w.reader(askRefund("evt-3", 50, -1)), "", 50, 100)
	rec.ID, rec.PIs, rec.Clear = "evt-9", []string{"pi_C", "pi_A"}, nil
	book.write(rec)
	w.want("one of the two was made", w.reader(askRefund("evt-4", 50, -1)), "refund_not_sent", 50, 100)
}

// v1.16.1 counted a tap refund as a later one, and the till booked that one.
func TestATapRefundThatWasBookedAsALaterOne(t *testing.T) {
	w := newTwoWays(t)
	w.b.paid["pi_B"] = 500
	refundBook{kv: w.kv, blobs: w.blobs}.write(openRefund{ID: "evt-1", Broker: true, Sent: true, PIs: []string{"pi_B"}, At: closedAt - day, Taken: map[string]string{takenAll: "evt-2"}})
	w.want("told", w.reader(askRefund("evt-3", 100, -1, "evt-1=not_refunded")), "", 100, 500)
}

// A record that names no payment says nothing about which one to look at.
func TestAnOpenRefundOfTheOtherWayWithoutAPayment(t *testing.T) {
	for _, broker := range []bool{true, false} {
		w := newTwoWays(t)
		w.named = true
		book := refundBook{kv: w.kv, blobs: w.blobs}
		book.write(openRefund{ID: "evt-1", Sale: "sale-1", Broker: broker, Amount: 500, At: closedAt - day})
		if broker {
			w.want("a tap refund", w.reader(askRefund("evt-2", 100, -1)), "refund_not_sent", 0, 0)
			w.want("another sale", w.reader(ofSale(askRefund("evt-3", 100, -1), "sale-2")), "", 100, 0)
		} else {
			w.want("a reader refund", w.tap(onTap("evt-2", 100)), "refund_not_sent", 0, 0)
			w.want("another sale", w.tap(ofSale(onTap("evt-3", 100), "sale-2")), "", 0, 100)
		}
	}
}

// Nothing older is open: the calls of a refund stay as they were.
func TestARefundOfOneWayMakesNoMoreCalls(t *testing.T) {
	w := newTwoWays(t)
	w.want("reader", w.reader(askRefund("evt-1", 100, -1)), "", 100, 0)
	w.want("tap", w.tap(onTap("evt-2", 100)), "", 100, 100)
	w.want("reader", w.reader(askRefund("evt-3", 100, -1)), "", 200, 100)
	if w.reads != 0 || w.b.status != 1 || w.api.posts != 2 {
		t.Errorf("%d reads, %d posts, %d status calls", w.reads, w.api.posts, w.b.status)
	}
	w.api.script = []string{"lost"} // open, but of another sale and of a record without a sale
	w.reader(ofSale(askRefund("evt-4", 100, -1), ""))
	w.want("tap", w.tap(onTap("evt-5", 100)), "", 300, 200)
	if w.b.status != 2 {
		t.Errorf("%d status calls", w.b.status)
	}
}

// S6: an older split that never arrived, and the till has booked exactly what
// Stripe shows: it may still arrive.
func TestAnOlderSplitWaitsAlsoWhenAllIsBooked(t *testing.T) {
	at(t, closedAt)
	b, book := newLegBroker(), newBook()
	b.paid["pi_A"], b.paid["pi_B"] = 100, 50
	b.drop = 1
	b.refund(book, splitTap("evt-1", 500, 300))
	p := func(id string) eventPayload {
		p := splitTap(id, 200, 100)
		a, c := int64(100), int64(50)
		p.OriginalPayments[0].RefundedAmount, p.OriginalPayments[1].RefundedAmount = &a, &c
		return p
	}
	at(t, closedAt+599)
	if reason := b.refund(book, p("evt-2")); reason != "refund_not_sent" || b.paid["pi_A"] != 100 {
		t.Errorf("too early: %q, paid %v", reason, b.paid)
	}
	at(t, closedAt+600)
	if reason := b.refund(book, p("evt-3")); reason != "" || b.paid["pi_A"] != 300 || b.paid["pi_B"] != 150 {
		t.Errorf("after ten minutes: %q, paid %v", reason, b.paid)
	}
	// One payment: the total shows the old one, and the till has booked it.
	b, book = newLegBroker(), newBook()
	at(t, closedAt)
	b.lose = 1
	b.refund(book, askRefund("evt-1", 500, 0))
	if reason := b.refund(book, askRefund("evt-2", 100, 500)); reason != "" {
		t.Errorf("shown and booked needs no wait: %q", reason)
	}
}

// S7: the plugin stopped after a split was written down and before the older
// refund was checked. The same id again is checked too.
func TestARepeatOfASplitThatWasNeverCheckedIsChecked(t *testing.T) {
	at(t, closedAt)
	b, book := newLegBroker(), newBook()
	b.lose = 1
	b.refund(book, askRefund("evt-1", 500, -1))
	rec := newOpenRefund(splitTap("evt-2", 400, 200))
	rec.Broker, rec.At = true, closedAt
	book.write(rec)
	at(t, closedAt+20*60)
	if reason := b.refund(book, splitTap("evt-2", 400, 200)); reason != "outcome_unknown" || b.next != 0 || b.paid["pi_A"] != 500 {
		t.Errorf("told %q, %d refund calls, paid %v", reason, b.next, b.paid)
	}
	if reason := b.refund(book, splitTap("evt-2", 400, 200, "evt-1=refunded")); reason != "" || b.paid["pi_A"] != 900 || b.paid["pi_B"] != 200 {
		t.Errorf("booked: told %q, paid %v", reason, b.paid)
	}

	// Sent is written before the first call; if that fails nothing goes out.
	b, book = newLegBroker(), newBook()
	b.lose = 1
	b.refund(book, splitTap("evt-1", 500, 300))
	if o, open, _ := book.find("evt-1"); !open || !o.Sent {
		t.Errorf("record %+v", o)
	}
	b, book = newLegBroker(), newBook()
	book.blobs = noSent{book.blobs.(*fakeBlobs)}
	if reason := b.refund(book, splitTap("evt-1", 500, 300)); reason != "refund_not_sent" || b.next != 0 {
		t.Errorf("not written: %q, %d calls", reason, b.next)
	}
}

type noSent struct{ *fakeBlobs }

func (b noSent) put(name string, v []byte) error {
	if strings.Contains(string(v), `"sent":true`) {
		return errNoBlobs
	}
	return b.fakeBlobs.put(name, v)
}
