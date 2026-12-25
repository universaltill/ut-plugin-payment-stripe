package main

// Older refunds that are not settled, before a new one is sent (ut-docs
// payment-provider-contract.md, closed_refunds). They were left without an
// answer and closed by a manager on the till: with a decision (closed_refunds),
// or without one ("Mark as handled": till v0.45.1 says nothing then, and the
// plugin sees only its own open record).
//
//   - The new refund is never answered from an older one.
//   - "refunded": the older one is done.
//   - "not_refunded", or no decision: Stripe is asked. Only when it shows that
//     the older one was not made and is not pending is it forgotten. Made,
//     pending or not readable: the record stays, nothing is sent, whatever the
//     amount, because the choice may have been wrong or the cashier may be
//     repeating the older refund. The way out is a "refunded" from the till, a
//     refunded_amount that explains all the money, or Stripe's Dashboard.
//   - refunded_amount explains all the money when it is Stripe's total and
//     nothing is pending: then the older one does not block, whatever it was. The
//     till also says "not_refunded" about a refund it has booked under another id.

import (
	"encoding/json"
	"slices"
	"strings"
)

const (
	closedRefunded    = "refunded"
	closedNotRefunded = "not_refunded"
)

// closedRefund is a refund a manager closed: refund_id is its event id.
type closedRefund struct {
	RefundID string `json:"refund_id"`
	Decision string `json:"decision"`
}

// closedRefunds never makes the event unreadable: a list that is not one means
// that the till said nothing.
type closedRefunds []closedRefund

func (c *closedRefunds) UnmarshalJSON(raw []byte) error {
	var list []closedRefund
	if json.Unmarshal(raw, &list) == nil {
		*c = list
	}
	return nil
}

// booked is what the till has booked as refunded on pi, -1 when it does not say.
func (p eventPayload) booked(pi string) int64 {
	for _, o := range p.OriginalPayments {
		if o.TransactionRef == pi && o.RefundedAmount != nil && !p.Reversal {
			return *o.RefundedAmount
		}
	}
	return -1
}

// sameReversal: r was made by another try of this reversal.
func (t refundTry) sameReversal(r refundRow, pi string) bool {
	id, ok := strings.CutPrefix(r.Metadata[refundMetaKey], "ut-refund-"+t.reversal)
	return ok && (id == "-"+pi || strings.HasPrefix(id, ":") && strings.HasSuffix(id, "-"+pi))
}

func (t refundTry) siblingReversal(o openRefund) bool {
	return t.reversal != "" && (o.ID == t.reversal || strings.HasPrefix(o.ID, t.reversal+":"))
}

// older is one refund to settle before the new one.
type older struct {
	openRefund
	notRefunded bool // the manager said so; else nobody said anything
	recorded    bool // there is an open record of it
}

// olderRefunds applies "refunded" and lists what is left. ok is false when a
// record cannot be read.
func olderRefunds(p eventPayload, t *refundTry) (list []older, ok bool) {
	decided := map[string]string{}
	for _, c := range p.ClosedRefunds {
		if c.RefundID != "" && c.RefundID != t.rec.ID && decided[c.RefundID] != closedNotRefunded {
			decided[c.RefundID] = c.Decision
		}
	}
	seen := map[string]bool{}
	for _, c := range p.ClosedRefunds { // also one on another payment of the sale
		d := decided[c.RefundID]
		if seen[c.RefundID] || d != closedRefunded && d != closedNotRefunded {
			continue
		}
		seen[c.RefundID] = true
		if t.book.blobs == nil {
			list = append(list, older{openRefund{ID: c.RefundID}, true, false})
			continue
		}
		o, open, err := t.book.find(c.RefundID)
		switch {
		case err != nil:
			return nil, false
		case d == closedRefunded:
			if open {
				t.book.end(c.RefundID)
			}
		default:
			o.ID = c.RefundID
			list = append(list, older{o, true, open})
		}
	}
	for _, o := range t.others {
		named := func(id string) bool { return id == o.ID || o.blob != "" && openBlobName(id) == o.blob }
		if !slices.ContainsFunc(p.ClosedRefunds, func(c closedRefund) bool { return seen[c.RefundID] && named(c.RefundID) }) {
			list = append(list, older{o, false, true})
		}
	}
	return list, true
}

// onItsWay: the last try of o was so short ago that its request may still
// arrive at Stripe.
func (b refundBook) onItsWay(o openRefund, now int64) bool {
	last := max(o.At, o.Last)
	if last > now { // the till's clock was ahead then: wait from now on
		o.At, o.Last = min(o.At, now), now
		if err := b.write(o); err != nil {
			logf("stripe: cannot correct the time of an open refund (%v)", err)
		}
		return true
	}
	return last > 0 && now-last < inFlight
}

// settleOlder settles the older refunds against Stripe's lists. blocked: one was
// made or may still be, so the new refund is not sent. refs are the payments of
// the new refund.
func settleOlder(api stripeAPI, p eventPayload, refs []string, t *refundTry) (blocked bool) {
	list, ok := olderRefunds(p, t)
	if !ok {
		logf("stripe: a closed refund's record cannot be read, nothing sent")
		return true
	}
	if len(list) == 0 {
		return false
	}
	lists := map[string][]refundRow{}
	read := func(pi string) []refundRow {
		if _, known := lists[pi]; !known {
			lists[pi], _, _ = listRefunds(api, pi)
		}
		return lists[pi]
	}
	for _, pi := range refs { // a repeat is answered from its own refund, by findRefund
		if slices.ContainsFunc(read(pi), func(r refundRow) bool { return t.rec.ID != "" && madeBy(r, t.rec, pi) != "" }) {
			t.earlier = true
			return false
		}
	}
	now := nowFn().Unix()
	for _, o := range list {
		if t.siblingReversal(o.openRefund) {
			continue // findRefund looks for it
		}
		if o.Broker {
			if !o.told(takenAll, t.rec.ID) && !settleTapHere(api, p, t.book, o, read, now) {
				return true
			}
			continue
		}
		pis := o.PIs
		if len(pis) == 0 {
			pis = refs
		}
		failed := false // Stripe shows it as failed or canceled: over
		for _, pi := range pis {
			rows := read(pi)
			if rows == nil {
				logf("stripe: an older refund on %s is not settled and Stripe's list cannot be read, nothing sent", maskRef(pi))
				return true
			}
			var total, unmarked int64
			made, pending := false, false
			for _, r := range rows {
				gone := refundVerdict(r.Status) == declineRefundDenied
				ours := madeBy(r, o.openRefund, pi) != ""
				failed = failed || ours && gone
				if gone {
					continue
				}
				total += r.Amount
				pending = pending || !r.done()
				if r.Metadata[refundMetaKey] == "" {
					unmarked += r.Amount
				}
				made = made || ours && !o.told(r.ID, t.rec.ID)
			}
			booked := p.booked(pi)
			switch {
			case made && (booked != total || o.notRefunded && pending):
				logf("stripe: an older refund on %s was made or is pending at Stripe and the till has not booked it: nothing sent. Check the payment in Stripe's Dashboard before the customer gets any other money", maskRef(pi))
				return true
			case o.notRefunded && (booked >= 0 && total > booked || booked < 0 && unmarked > 0):
				logf("stripe: a refund was closed as not refunded, but Stripe shows money on %s that nobody here explains: nothing sent. Check the payment in Stripe's Dashboard", maskRef(pi))
				return true
			}
		}
		if !o.recorded || len(o.PIs) == 0 && !o.notRefunded {
			continue // a record on an unknown payment stays; it must not stop the shop
		}
		if !failed && t.book.onItsWay(o.openRefund, now) {
			logf("stripe: an older refund was tried less than %d minutes ago and may still arrive: nothing sent", inFlight/60)
			return true
		}
		t.book.end(o.ID)
	}
	return false
}

// judge weighs the total that Stripe shows as refunded on pi against a refund of
// which there is no marked row: one made by Tap to Pay, or any one seen from
// there. over: it was not made, or the till has booked it. wait: unless its last
// try is long ago, it may still arrive. pending: a refund in the total is not
// finished; the broker's total does not show that.
func (o older) judge(pi string, total, booked int64, pending bool) (over, wait bool) {
	before := o.Before
	if len(o.PIs) > 1 {
		before = nil // of which payment is not known
	}
	// Clear: shown before; the total has grown by later refunds.
	notMade := total == 0 || before != nil && total <= *before || slices.Contains(o.Clear, pi)
	// After "not refunded" money that the till has not booked counts as this
	// refund's, also when it was shown as not made before.
	unbooked := o.notRefunded && booked >= 0 && total > booked
	over = !unbooked && (notMade || total == booked && !(o.notRefunded && pending) || o.notRefunded && before == nil && total < booked)
	shown := before != nil && total > *before
	return over, o.recorded && !shown
}

// settleTapHere settles an open Tap to Pay refund before one on the reader, with
// the shop's own key. false: it was made or cannot be ruled out. That refund has
// no mark of ours, so the totals decide, as in tapSettleOlder. The tap payment may
// be on another Stripe account: an empty list counts only when this key can read
// the payment. The next tap refund on that card settles it too.
func settleTapHere(api stripeAPI, p eventPayload, book refundBook, o older, read func(string) []refundRow, now int64) bool {
	no := func(pi, why string) bool {
		logf("stripe: an open Tap to Pay refund of this sale (%s) %s: nothing sent. Check the payment in Stripe's Dashboard before the customer gets any other money", maskRef(pi), why)
		return false
	}
	if len(o.PIs) == 0 {
		return no("", "names no payment")
	}
	for _, pi := range o.PIs {
		if slices.Contains(o.Clear, pi) && !o.notRefunded {
			continue
		}
		rows := read(pi)
		if rows == nil {
			return no(pi, "cannot be looked up")
		}
		if len(rows) == 0 {
			if _, reason := readPI(api, pi); reason != "" {
				return no(pi, "cannot be looked up")
			}
		}
		total, pending := int64(0), false
		for _, r := range rows {
			if refundVerdict(r.Status) != declineRefundDenied {
				total += r.Amount
				pending = pending || !r.done()
			}
		}
		over, wait := o.judge(pi, total, p.booked(pi), pending)
		if !over {
			return no(pi, "was made or cannot be ruled out, and the till has not booked it")
		}
		if wait && book.onItsWay(o.openRefund, now) {
			return no(pi, "was tried a short time ago and may still arrive")
		}
		if !slices.Contains(o.Clear, pi) {
			o.Clear = append(o.Clear, pi)
		}
	}
	o.Void = true
	return !o.recorded || book.write(o.openRefund) == nil
}

// tapSettleOlder is settleOlder on the broker path. The broker gives no list,
// only the total of a payment, so the total before the older refund is compared
// with the total now. When it cannot be read nothing is sent, also not a first
// refund of one payment: without its total it could never be settled itself
// (every ut-cloud version with a broker answers refunded_minor). done: another
// try of this reversal was made.
//
// pays are the payments of the new refund. A till binds the call to one of them
// (v0.45.1: a refund of several is not bound at all, every call is refused), so
// the total of another payment is asked by name and may be refused. What was
// shown as not made is noted per payment (Clear): an older refund of several
// payments is then settled by one refund to each card.
func tapSettleOlder(b brokerAPI, p eventPayload, t refundTry, amount int64, pays []string) (done bool, reason string) {
	single := len(pays) == 1
	if t.rec.ID == "" || t.earlier && t.rec.Sent {
		return false, "" // the cloud finds this id's own refund
	}
	if t.earlier && !single {
		// Before v1.16.3 a split was sent without Sent: a refusal proves nothing.
		defer func() {
			if reason == declineRefundNotSent {
				reason = errOutcomeUnknown
			}
		}()
	}
	if p.Reversal && p.AuthorizeRequestID != "" {
		t.reversal = "reversal:" + p.AuthorizeRequestID
	}
	list, ok := olderRefunds(p, &t)
	if !ok {
		logf("stripe_tap: a closed refund's record cannot be read, nothing sent")
		return false, declineRefundNotSent
	}
	totals := map[string]int64{} // -1: not readable
	read := func(pi string) (int64, bool) {
		if _, known := totals[pi]; !known {
			name := pi
			if single && pi == pays[0] {
				name = "" // the one the call is bound to
			}
			totals[pi] = -1
			if n, ok := tapRefunded(b, name); ok {
				totals[pi] = n
			}
		}
		return totals[pi], totals[pi] >= 0
	}
	var now int64
	if single {
		if now, ok = read(pays[0]); !ok {
			logf("stripe_tap: cannot read what is refunded so far, nothing sent")
			return false, declineRefundNotSent
		}
	}
	clock := nowFn().Unix()
	for _, o := range list {
		if o.blob != "" || o.told(takenAll, t.rec.ID) {
			continue // damaged: on an unknown payment; told: the till has booked it
		}
		if o.Taken[takenAll] == t.rec.ID {
			return false, errOutcomeUnknown // an older version may have approved this very id
		}
		if t.siblingReversal(o.openRefund) {
			if single && o.Before != nil && now-*o.Before >= amount {
				return true, ""
			}
			continue // the whole payment again: Stripe refuses more than is left
		}
		pis := o.PIs
		if len(pis) == 0 {
			pis = pays
		}
		// A reader refund that names no payment: which card to look at is not known.
		blocked := len(o.PIs) == 0 && !o.Broker && o.recorded
		for _, pi := range pis {
			cleared := slices.Contains(o.Clear, pi)
			if cleared && !o.notRefunded {
				continue
			}
			total, ok := read(pi)
			over, wait := o.judge(pi, total, p.booked(pi), false)
			if !ok || !over {
				blocked = true
				continue
			}
			if wait && t.book.onItsWay(o.openRefund, clock) {
				logf("stripe_tap: an older refund was tried less than %d minutes ago and may still arrive: nothing sent", inFlight/60)
				return false, declineRefundNotSent
			}
			if !cleared {
				o.Clear = append(o.Clear, pi)
			}
		}
		o.Void = o.Void || !blocked
		if o.recorded && t.book.write(o.openRefund) != nil {
			return false, declineRefundNotSent
		}
		if blocked {
			logf("stripe_tap: an older refund was made or cannot be ruled out, and the till has not booked it: nothing sent. Check the payment in Stripe's Dashboard before the customer gets any other money")
			return false, declineRefundNotSent
		}
	}
	rec := t.rec
	rec.Sent = true
	if single {
		rec.Amount, rec.Before = amount, &now
	}
	if t.book.write(rec) != nil {
		return false, declineRefundNotSent
	}
	return false, ""
}
