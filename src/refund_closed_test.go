package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// A refund that the till closed (a manager's decision in closed_refunds, or
// "Mark as handled", which till v0.45.1 does not tell the plugin) and a new
// refund of the same sale (ut-docs payment-provider-contract.md): the new one is
// never answered from the closed one, and it is sent only when Stripe shows that
// the closed one was not made and is not pending.

const closedAt = 1_800_000_000

// askRefund is the .refund event as the till sends it. booked < 0: no refunded_amount.
func askRefund(id string, amount, booked int64, closed ...string) eventPayload {
	leg := map[string]any{"transaction_ref": "pi_A", "amount": 1250}
	if booked >= 0 {
		leg["refunded_amount"] = booked
	}
	p := map[string]any{"amount": amount, "original_sale_id": "sale-1", "original_payments": []any{leg}}
	list := []any{}
	for _, c := range closed {
		of, decision, _ := strings.Cut(c, "=")
		list = append(list, map[string]string{"refund_id": of, "decision": decision})
	}
	if len(list) > 0 {
		p["closed_refunds"] = list
	}
	raw, _ := json.Marshal(map[string]any{"id": id, "type": "payment.stripe.refund", "payload": p})
	return parseEvent(raw).Payload
}

// shop is one plugin with its storage, on the direct or the broker path.
type shop struct {
	refund func(p eventPayload) string
	paid   func() int64
	book   refundBook
	lose   func(made bool)
	broken func(bool)
	clear  func()
	mark   func(status string) // the first refund's status at Stripe
}

func shops(t *testing.T) map[string]*shop {
	t.Helper()
	at(t, closedAt)
	api := newLedger(map[string]int64{"pi_A": 1250, "pi_B": 1250})
	kv, blobs := memKV{}, newFakeBlobs()
	direct := &shop{
		book: refundBook{kv: kv, blobs: blobs},
		refund: func(p eventPayload) string {
			_, reason := refundSale(api, kv, linkStore{blobs: blobs}, p)
			return reason
		},
		paid: func() (n int64) {
			for _, r := range api.made {
				if r["status"] != "failed" && r["status"] != "canceled" {
					n += r["amount"].(int64)
				}
			}
			return n
		},
		lose: func(made bool) { api.script = []string{map[bool]string{true: "lost", false: "drop"}[made]} },
		broken: func(b bool) {
			api.getErr = map[bool]int{true: 500}[b]
		},
		clear: func() { api.script = nil },
		mark:  func(status string) { api.made[0]["status"] = status },
	}
	id, book := "", newBook()
	b := &cloudBroker{made: map[string]bool{}, key: func() string { return id }}
	tap := &shop{
		book: book,
		refund: func(p eventPayload) string {
			id = p.EventID
			_, reason := tapRefund(b, book, p)
			return reason
		},
		paid:   func() int64 { return b.paid },
		lose:   func(made bool) { b.script = []string{map[bool]string{true: "offline, done", false: "offline"}[made]} },
		broken: func(x bool) { b.noStatus = x },
		clear:  func() { b.script = nil },
	}
	return map[string]*shop{"direct": direct, "broker": tap}
}

// The first refund (500) got no answer; the till closed it and asks again.
func TestANewRefundAfterAClosedOne(t *testing.T) {
	const notSent = "refund_not_sent"
	for _, c := range []struct {
		name     string
		made     bool
		closed   string // "" = Mark as handled: the till says nothing
		amount   int64
		booked   int64 // -1: the till does not say
		want     string
		wantPaid int64
	}{
		{"made, handled, same amount", true, "", 500, -1, notSent, 500},
		{"made, handled, another amount", true, "", 300, -1, notSent, 500},
		{"made, handled, not booked", true, "", 500, 0, notSent, 500},
		{"made, handled, but booked", true, "", 500, 500, "", 1000},
		{"never made, handled, same amount", false, "", 500, -1, "", 500},
		{"never made, handled, another amount", false, "", 300, -1, "", 300},
		{"made, not refunded, same amount", true, "not_refunded", 500, -1, notSent, 500},
		{"made, not refunded, smaller", true, "not_refunded", 300, -1, notSent, 500},
		{"made, not refunded, larger", true, "not_refunded", 700, -1, notSent, 500},
		{"made, not refunded, booked 0, same amount", true, "not_refunded", 500, 0, notSent, 500},
		{"made, not refunded, booked 0, another amount", true, "not_refunded", 400, 0, notSent, 500},
		{"never made, not refunded, same amount", false, "not_refunded", 500, -1, "", 500},
		{"never made, not refunded, another amount", false, "not_refunded", 300, 0, "", 300},
		{"made, refunded, same amount", true, "refunded", 500, -1, "", 1000},
		{"made, refunded, booked, same amount", true, "refunded", 500, 500, "", 1000},
		{"made, refunded, another amount", true, "refunded", 300, 500, "", 800},
		{"made, a word nobody knows", true, "handled", 500, -1, notSent, 500},
	} {
		for path, s := range shops(t) {
			at(t, closedAt)
			s.lose(c.made)
			if reason := s.refund(askRefund("evt-1", 500, 0)); reason != "outcome_unknown" {
				t.Fatalf("%s, %s: setup %q", c.name, path, reason)
			}
			at(t, closedAt+20*60)
			var closed []string
			if c.closed != "" {
				closed = []string{"evt-1=" + c.closed}
			}
			for try := range 2 { // a refusal stays one, also when it is asked again
				if try == 1 && c.want == "" {
					break
				}
				if reason := s.refund(askRefund("evt-2", c.amount, c.booked, closed...)); reason != c.want || s.paid() != c.wantPaid {
					t.Errorf("%s, %s: told %q with %d paid, want %q with %d", c.name, path, reason, s.paid(), c.want, c.wantPaid)
				}
			}
		}
	}
}

func TestAClosedRefundThatCannotBeReadBlocks(t *testing.T) {
	for _, closed := range [][]string{nil, {"evt-1=not_refunded"}} {
		for path, s := range shops(t) {
			at(t, closedAt)
			s.lose(false)
			s.refund(askRefund("evt-1", 500, 0))
			at(t, closedAt+10*day)
			s.broken(true)
			if reason := s.refund(askRefund("evt-2", 300, 0, closed...)); reason != "refund_not_sent" || s.paid() != 0 {
				t.Errorf("%s %q: told %q, paid %d", path, closed, reason, s.paid())
			}
			if open, _ := s.book.isOpen("evt-1"); !open {
				t.Errorf("%s %q: the record is gone", path, closed)
			}
			s.broken(false)
			if reason := s.refund(askRefund("evt-3", 300, 0, closed...)); reason != "" || s.paid() != 300 {
				t.Errorf("%s %q: readable again: %q, paid %d", path, closed, reason, s.paid())
			}
		}
	}
}

// Stripe answered nothing a moment ago: the request may still arrive.
func TestAClosedRefundThatMayStillBeOnItsWayBlocks(t *testing.T) {
	for _, closed := range [][]string{nil, {"evt-1=not_refunded"}} {
		for path, s := range shops(t) {
			at(t, closedAt)
			s.lose(false)
			s.refund(askRefund("evt-1", 500, 0))
			at(t, closedAt+20*60)
			s.lose(false)
			s.refund(askRefund("evt-1", 500, 0)) // tried again now
			at(t, closedAt+25*60)
			if reason := s.refund(askRefund("evt-2", 300, 0, closed...)); reason != "refund_not_sent" || s.paid() != 0 {
				t.Errorf("%s %q, 5 minutes later: told %q, paid %d", path, closed, reason, s.paid())
			}
			at(t, closedAt+31*60)
			if reason := s.refund(askRefund("evt-3", 300, 0, closed...)); reason != "" || s.paid() != 300 {
				t.Errorf("%s %q, 11 minutes later: told %q, paid %d", path, closed, reason, s.paid())
			}
		}
	}
}

func TestAClosedRefundByItsStatusAtStripe(t *testing.T) {
	for status, want := range map[string]string{
		"pending": "refund_not_sent", "requires_action": "refund_not_sent", "a_new_word": "refund_not_sent", "succeeded": "refund_not_sent",
		"failed": "", "canceled": "",
	} {
		for _, closed := range [][]string{nil, {"evt-1=not_refunded"}} {
			s := shops(t)["direct"]
			s.lose(true)
			s.refund(askRefund("evt-1", 500, 0))
			s.mark(status)
			at(t, closedAt+20*60)
			if reason := s.refund(askRefund("evt-2", 300, 0, closed...)); reason != want {
				t.Errorf("%s %q: told %q, want %q", status, closed, reason, want)
			}
		}
	}
}

// The plugin was installed again, or its record was closed when Stripe said yes
// and the till never heard it.
func TestNotRefundedIsCheckedWithoutARecord(t *testing.T) {
	for path, s := range shops(t) {
		at(t, closedAt)
		if reason := s.refund(askRefund("evt-1", 500, 0)); reason != "" {
			t.Fatal(reason)
		}
		for _, booked := range []int64{-1, 0} {
			if reason := s.refund(askRefund("evt-2", 300, booked, "evt-1=not_refunded")); reason != "refund_not_sent" || s.paid() != 500 {
				t.Errorf("%s, booked %d: told %q, paid %d", path, booked, reason, s.paid())
			}
		}
	}
}

// The manager chose "not refunded", which was right, and later refunds of the
// till carry the same decision for 90 days: they are ordinary refunds.
func TestARightDecisionDoesNotBlockLaterRefunds(t *testing.T) {
	for _, tell := range []bool{true, false} { // the till says what it booked, or not
		for path, s := range shops(t) {
			at(t, closedAt)
			s.lose(false)
			s.refund(askRefund("evt-1", 500, 0))
			at(t, closedAt+20*60)
			booked := int64(0)
			for i, id := range []string{"evt-2", "evt-3", "evt-4"} {
				say := booked
				if !tell {
					say = -1
				}
				if reason := s.refund(askRefund(id, 300, say, "evt-1=not_refunded")); reason != "" {
					t.Errorf("%s, told %v: refund %d: %q", path, tell, i+1, reason)
				}
				booked += 300
			}
			if s.paid() != 900 {
				t.Errorf("%s, told %v: paid %d", path, tell, s.paid())
			}
		}
	}
}

// The shop paid the customer in Stripe's Dashboard after the till had failed:
// money nobody here explains counts as made.
func TestMoneyFromTheDashboardCountsAsMade(t *testing.T) {
	for _, booked := range []int64{-1, 0} {
		at(t, closedAt)
		api := newLedger(map[string]int64{"pi_A": 1250})
		kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
		api.script = []string{"drop"}
		refundSale(api, kv, links, askRefund("evt-1", 500, 0))
		api.oldRefund("pi_A", 499, closedAt+60)
		at(t, closedAt+10*day)
		if _, reason := refundSale(api, kv, links, askRefund("evt-2", 500, booked, "evt-1=not_refunded")); reason != "refund_not_sent" || len(api.made) != 1 {
			t.Errorf("booked %d: told %q, %d refunds", booked, reason, len(api.made))
		}
		if _, reason := refundSale(api, kv, links, askRefund("evt-3", 500, 499, "evt-1=not_refunded")); reason != "" {
			t.Errorf("the till has booked it: %q", reason)
		}
	}
}

// The closed refund was on two payments, or on another one than the new refund.
func TestAClosedRefundOnAnotherPaymentOfTheSale(t *testing.T) {
	at(t, closedAt)
	api := newLedger(map[string]int64{"pi_A": 1250, "pi_B": 1250})
	kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
	api.script = []string{"lost"}
	refundSale(api, kv, links, askRefund("evt-1", 500, 0))
	at(t, closedAt+10*day)
	b := askRefund("evt-2", 300, 0, "evt-1=not_refunded")
	b.OriginalPayments[0].TransactionRef = "pi_B"
	if _, reason := refundSale(api, kv, links, b); reason != "refund_not_sent" || api.refunded["pi_B"] != 0 {
		t.Errorf("told %q, paid %v", reason, api.refunded)
	}
	both := refundEvent(700, askLeg("pi_B", 1250, 300), askLeg("pi_A", 1250, 400))
	both.EventID = "evt-3"
	if _, reason := refundSale(api, kv, links, both); reason != "refund_not_sent" || api.refunded["pi_B"] != 0 {
		t.Errorf("a split refund: told %q, paid %v; no part may go before every payment was looked at", reason, api.refunded)
	}
}

// v1.14.2 to v1.16.1 counted an older refund as a newer one and wrote it down;
// the till has booked that one.
func TestARefundThatAnOlderVersionCountedIsNotOpen(t *testing.T) {
	for path, s := range shops(t) {
		at(t, closedAt)
		s.lose(true)
		s.refund(askRefund("evt-1", 500, 0))
		o, _, _ := s.book.find("evt-1")
		o.Taken = map[string]string{"*": "evt-2", "re_1": "evt-2"}
		if err := s.book.write(o); err != nil {
			t.Fatal(err)
		}
		at(t, closedAt+10*day)
		if reason := s.refund(askRefund("evt-3", 500, -1)); reason != "" || s.paid() != 1000 {
			t.Errorf("%s: told %q, paid %d", path, reason, s.paid())
		}
	}
}

// A repeat of the same id is still answered from its own refund, whatever else
// is open or closed on the payment.
func TestARepeatIsAnsweredFromItsOwnRefund(t *testing.T) {
	for path, s := range shops(t) {
		at(t, closedAt)
		s.lose(true)
		s.refund(askRefund("evt-1", 500, 0))
		if reason := s.refund(askRefund("evt-1", 500, 0, "evt-0=not_refunded")); reason != "" || s.paid() != 500 {
			t.Errorf("%s: told %q, paid %d", path, reason, s.paid())
		}
	}
}

// Every order of three refunds, with what a till can say, against the rule: a
// refund that got money and was not decided as refunded stops every later one; an
// approval always has its own money.
func TestNoOrderOfRefundsPaysTwiceOrApprovesForNothing(t *testing.T) {
	outcomes := []string{"ok", "lost", "drop"}
	type step struct {
		amount            int64
		outcome, decision string
	}
	for _, o1 := range outcomes {
		for _, d1 := range []string{"", "refunded", "not_refunded"} {
			for _, a2 := range []int64{500, 300} {
				for _, o2 := range outcomes {
					for _, d2 := range []string{"", "refunded", "not_refunded"} {
						steps := []step{{500, o1, d1}, {a2, o2, d2}, {200, "ok", ""}}
						for path, s := range shops(t) {
							at(t, closedAt)
							var closed []string
							paid, stopped := int64(0), false
							for i, st := range steps {
								at(t, closedAt+int64(i)*20*60)
								s.clear()
								if st.outcome != "ok" {
									s.lose(st.outcome == "lost")
								}
								want := map[string]string{"ok": "", "lost": "outcome_unknown", "drop": "outcome_unknown"}[st.outcome]
								if stopped {
									want = "refund_not_sent"
								} else if st.outcome != "drop" {
									paid += st.amount
								}
								id := fmt.Sprintf("evt-%d", i+1)
								if reason := s.refund(askRefund(id, st.amount, -1, closed...)); reason != want || s.paid() != paid {
									t.Fatalf("%s %+v: refund %d: told %q with %d paid, want %q with %d", path, steps, i+1, reason, s.paid(), want, paid)
								}
								if !stopped && st.outcome != "ok" && st.decision != "" {
									closed = append(closed, id+"="+st.decision)
								}
								stopped = stopped || st.outcome == "lost" && st.decision != "refunded"
							}
						}
					}
				}
			}
		}
	}
}

func TestOddDecisions(t *testing.T) {
	for _, c := range []struct {
		name   string
		booked int64
		closed []string
		want   string
	}{
		{"both decisions: the careful one counts", -1, []string{"evt-1=not_refunded", "evt-1=refunded"}, "refund_not_sent"},
		{"both decisions, the other way round", -1, []string{"evt-1=refunded", "evt-1=not_refunded"}, "refund_not_sent"},
		{"made and booked, but the manager says not refunded", 500, []string{"evt-1=not_refunded"}, "refund_not_sent"},
		{"about the refund itself", -1, []string{"evt-1=refunded", "evt-2=not_refunded"}, ""},
		{"no id", -1, []string{"evt-1=refunded", "=not_refunded"}, ""},
	} {
		s := shops(t)["direct"]
		s.lose(true)
		s.refund(askRefund("evt-1", 500, 0))
		at(t, closedAt+20*60)
		if reason := s.refund(askRefund("evt-2", 300, c.booked, c.closed...)); reason != c.want {
			t.Errorf("%s: told %q, want %q", c.name, reason, c.want)
		}
	}
	// The refund itself is in the list and there is money from the Dashboard: that
	// says nothing about it.
	at(t, closedAt)
	api := newLedger(map[string]int64{"pi_A": 1250})
	api.oldRefund("pi_A", 100, closedAt-20*day)
	if _, reason := refundSale(api, memKV{}, linkStore{blobs: newFakeBlobs()}, askRefund("evt-2", 300, 100, "evt-2=not_refunded")); reason != "" {
		t.Errorf("only itself: %q", reason)
	}
	// A list that is not one does not lose the rest of the event.
	p := parseEvent([]byte(`{"id":"e","payload":{"amount":500,"closed_refunds":"yes","original_payments":[{"transaction_ref":"pi_A"}]}}`)).Payload
	if p.Amount != 500 || len(p.OriginalPayments) != 1 || p.ClosedRefunds != nil {
		t.Errorf("%+v", p)
	}
}

// The till's clock was a day ahead at the older refund: wait ten minutes from
// now, not a day.
func TestAnOlderRefundFromTheFuture(t *testing.T) {
	for path, s := range shops(t) {
		at(t, closedAt+day)
		s.lose(false)
		s.refund(askRefund("evt-1", 500, 0))
		at(t, closedAt)
		if reason := s.refund(askRefund("evt-2", 300, 0)); reason != "refund_not_sent" {
			t.Errorf("%s: at once: %q", path, reason)
		}
		at(t, closedAt+11*60)
		if reason := s.refund(askRefund("evt-3", 300, 0)); reason != "" {
			t.Errorf("%s: 11 minutes later: %q", path, reason)
		}
	}
}

// Broker only: the total is all there is.
func TestTheBrokerTotalDecides(t *testing.T) {
	zero, grown := int64(0), int64(200)
	for _, c := range []struct {
		name   string
		rec    *openRefund // about evt-1
		paid   int64
		booked int64
		closed string
		want   string
	}{
		{"no total from before, money shows", &openRefund{Amount: 500}, 500, -1, "", "refund_not_sent"},
		{"no total from before, nothing shows", &openRefund{Amount: 500}, 0, -1, "", ""},
		{"no total from before, all booked", &openRefund{Amount: 500}, 500, 500, "", ""},
		{"no record, all booked", nil, 500, 500, "not_refunded", ""},
		{"no record, more booked than shows", nil, 300, 500, "not_refunded", ""},
		{"more booked than shows, but it grew", &openRefund{Amount: 500, Before: &zero}, 500, 700, "not_refunded", "refund_not_sent"},
		{"not made then, and money nobody booked now", &openRefund{Amount: 500, Before: &zero, Void: true}, 300, 0, "not_refunded", "refund_not_sent"},
		{"not made, but older money nobody booked", &openRefund{Amount: 500, Before: &grown}, 200, 0, "not_refunded", "refund_not_sent"},
		{"on another payment", &openRefund{Amount: 500, Before: &zero, PIs: []string{"pi_B"}}, 0, 0, "not_refunded", "refund_not_sent"},
	} {
		at(t, closedAt)
		book := newBook()
		if c.rec != nil {
			c.rec.ID, c.rec.Broker, c.rec.Sent, c.rec.At = "evt-1", true, true, closedAt-day
			if c.rec.PIs == nil {
				c.rec.PIs = []string{"pi_A"}
			}
			book.write(*c.rec)
		}
		b := &cloudBroker{made: map[string]bool{}, key: func() string { return "evt-2" }, paid: c.paid}
		var closed []string
		if c.closed != "" {
			closed = []string{"evt-1=" + c.closed}
		}
		if _, reason := tapRefund(b, book, askRefund("evt-2", 200, c.booked, closed...)); reason != c.want {
			t.Errorf("%s: %q, want %q", c.name, reason, c.want)
		}
	}
	// Two payments: one total cannot settle them.
	both := refundEvent(700, askLeg("pi_B", 1250, 300), askLeg("pi_A", 1250, 400))
	both.EventID, both.ClosedRefunds = "evt-2", closedRefunds{{"evt-1", "not_refunded"}}
	b := &cloudBroker{made: map[string]bool{}, key: func() string { return "evt-2" }}
	if _, reason := tapRefund(b, newBook(), both); reason != "refund_not_sent" || b.paid != 0 {
		t.Errorf("two payments: %q, paid %d", reason, b.paid)
	}
}

// More refunds than one page: the list does not show everything.
func TestAListWithMorePagesIsNotRead(t *testing.T) {
	at(t, closedAt)
	api := newLedger(map[string]int64{"pi_A": 1250})
	kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
	api.script = []string{"drop"}
	refundSale(api, kv, links, askRefund("evt-1", 500, 0))
	at(t, closedAt+10*day)
	posts := api.posts
	if _, reason := refundSale(morePages{api}, kv, links, askRefund("evt-2", 500, 0)); reason != "refund_not_sent" || api.posts != posts {
		t.Errorf("told %q", reason)
	}
}

type morePages struct{ stripeAPI }

func (m morePages) call(method, path, form, idem string) ([]byte, int, bool) {
	if method == "GET" {
		return []byte(`{"object":"list","has_more":true,"data":[]}`), 200, true
	}
	return m.stripeAPI.call(method, path, form, idem)
}

// The till was stopped after Stripe said yes and asks the same id again days
// later, when Stripe has forgotten the key.
func TestALateRepeatIsAnsweredFromItsOwnRefund(t *testing.T) {
	for _, dashboard := range []bool{true, false} {
		at(t, closedAt)
		api := newLedger(map[string]int64{"pi_A": 1250})
		kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
		refundSale(api, kv, links, askRefund("evt-2", 300, 0))
		if dashboard {
			api.oldRefund("pi_A", 100, closedAt)
		}
		clear(api.byKey)
		at(t, closedAt+10*day)
		if _, reason := refundSale(api, kv, links, askRefund("evt-2", 300, -1, "evt-1=not_refunded")); reason != "" || api.posts != 1 {
			t.Errorf("Dashboard %v: told %q, %d requests", dashboard, reason, api.posts)
		}
	}
}

// A manager's Retry of a reversal has a new id and is the same refund, so it is
// answered from the first try (contract: "reversal:<authorize_request_id>:<n>").
func TestAReversalRetriedByAManagerIsTheSameRefund(t *testing.T) {
	for path, s := range shops(t) {
		at(t, closedAt)
		p := askRefund("reversal:a", 1250, -1)
		p.Reversal, p.AuthorizeRequestID = true, "a"
		s.lose(true)
		if reason := s.refund(p); reason != "outcome_unknown" {
			t.Fatalf("%s: setup %q", path, reason)
		}
		p.EventID = "reversal:a:2"
		if reason := s.refund(p); reason != "" || s.paid() != 1250 {
			t.Errorf("%s: told %q, paid %d", path, reason, s.paid())
		}
		q := askRefund("reversal:ab", 200, -1) // another payment's id that begins alike
		q.Reversal, q.AuthorizeRequestID = true, "ab"
		if reason := s.refund(q); reason == "" {
			t.Errorf("%s: approved from another reversal", path)
		}
	}
}

// ---- review of PR 34 ----

func onPI(p eventPayload, pi string) eventPayload {
	p.OriginalPayments = append([]origPayment{}, p.OriginalPayments...)
	p.OriginalPayments[0].TransactionRef = pi
	return p
}

func ofSale(p eventPayload, sale string) eventPayload { p.OriginalSaleID = sale; return p }

// S1: 500 went back to card A with a lost answer and was marked as handled; the
// next refund of the sale goes to card B.
func TestAnOlderRefundOnAnotherCardOfTheSaleBlocks(t *testing.T) {
	for _, made := range []bool{true, false} {
		at(t, closedAt)
		api := newLedger(map[string]int64{"pi_A": 1250, "pi_B": 1250, "pi_C": 1250})
		kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
		links.blobs.put(marksSinceBlob, []byte("1")) // no look for unmarked refunds
		api.script = []string{map[bool]string{true: "lost", false: "drop"}[made]}
		refundSale(api, kv, links, askRefund("evt-1", 500, -1))
		at(t, closedAt+60)
		if _, reason := refundSale(api, kv, links, ofSale(onPI(askRefund("evt-9", 100, -1), "pi_C"), "sale-2")); reason != "" || api.gets != 0 {
			t.Errorf("made %v: another sale: %q, %d lists read", made, reason, api.gets)
		}
		if _, reason := refundSale(api, kv, links, onPI(askRefund("evt-2", 500, -1), "pi_B")); reason != "refund_not_sent" {
			t.Errorf("made %v: at once: %q", made, reason)
		}
		at(t, closedAt+20*60)
		want := map[bool]string{true: "refund_not_sent", false: ""}[made]
		if _, reason := refundSale(api, kv, links, onPI(askRefund("evt-2", 500, -1), "pi_B")); reason != want || made && api.refunded["pi_B"] != 0 {
			t.Errorf("made %v: told %q, paid %v, want %q", made, reason, api.refunded, want)
		}
		if made {
			if _, reason := refundSale(api, kv, links, onPI(askRefund("evt-3", 500, -1, "evt-1=refunded"), "pi_B")); reason != "" {
				t.Errorf("the till counted it: %q", reason)
			}
		}
	}
}

// A record of v1.16.1 has no sale. It is one of an unknown sale: it must not stop
// the shop, so a refund on another payment is sent. A repeat writes the sale down.
func TestARecordWithoutASale(t *testing.T) {
	at(t, closedAt)
	api := newLedger(map[string]int64{"pi_A": 1250, "pi_B": 1250})
	kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
	api.script = []string{"lost"}
	refundSale(api, kv, links, ofSale(askRefund("evt-1", 500, -1), ""))
	at(t, closedAt+20*60)
	if _, reason := refundSale(api, kv, links, onPI(askRefund("evt-2", 100, -1), "pi_B")); reason != "" {
		t.Errorf("another payment: %q", reason)
	}
	if _, reason := refundSale(api, kv, links, ofSale(onPI(askRefund("evt-5", 100, -1), "pi_B"), "")); reason != "" {
		t.Errorf("another payment, and no sale here either: %q", reason)
	}
	if _, reason := refundSale(api, kv, links, askRefund("evt-3", 100, -1)); reason != "refund_not_sent" {
		t.Errorf("the same payment: %q", reason)
	}
	api.getErr = 500
	refundSale(api, kv, links, askRefund("evt-1", 500, -1))
	api.getErr = 0
	if _, reason := refundSale(api, kv, links, onPI(askRefund("evt-4", 100, -1), "pi_B")); reason != "refund_not_sent" {
		t.Errorf("after a repeat the sale is known: %q", reason)
	}
}

// S2: the till names no payment (the plugin knows it from the sale). Refunds of
// other sales are none of its business.
func TestASaleWithoutAReferenceIsNotStoppedByOtherSales(t *testing.T) {
	at(t, closedAt)
	api := newLedger(map[string]int64{"pi_A": 1250, "pi_B": 1250, "pi_C": 1250})
	kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
	links.blobs.put(marksSinceBlob, []byte("1")) // no look for unmarked refunds
	links.add("sale-2", "pi_B", nowFn())
	api.script = []string{"lost"}
	refundSale(api, kv, links, askRefund("evt-1", 500, -1))
	at(t, closedAt+20*60)
	p := ofSale(askRefund("evt-2", 300, -1), "sale-2")
	p.OriginalPayments = nil
	api.script = []string{"lost"}
	if _, reason := refundSale(api, kv, links, p); reason != "outcome_unknown" || api.refunded["pi_B"] != 300 || api.gets != 0 {
		t.Errorf("told %q, paid %v, %d lists read", reason, api.refunded, api.gets)
	}
	// It is open now, and no business of a third sale.
	if _, reason := refundSale(api, kv, links, ofSale(onPI(askRefund("evt-9", 100, -1), "pi_C"), "sale-3")); reason != "" || api.gets != 0 {
		t.Errorf("a third sale: %q, %d lists read", reason, api.gets)
	}
	at(t, closedAt+40*60)
	p.EventID = "evt-3"
	if _, reason := refundSale(api, kv, links, p); reason != "refund_not_sent" || api.refunded["pi_B"] != 300 {
		t.Errorf("its own older one: told %q, paid %v", reason, api.refunded)
	}
}

// S3: a row that says nothing is not a list that shows nothing.
func TestARowThatCannotBeReadIsNoProof(t *testing.T) {
	for _, row := range []string{`null`, `{}`, `{"id":"re_1","amount":null,"status":"succeeded"}`, `{"id":"re_1","status":"succeeded"}`,
		`{"amount":500,"status":"succeeded"}`, `{"id":"re_1","amount":0,"status":"succeeded"}`, `{"id":"re_1","amount":-500,"status":"succeeded"}`} {
		at(t, closedAt)
		api := newLedger(map[string]int64{"pi_A": 1250})
		kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
		api.script = []string{"lost"}
		refundSale(api, kv, links, askRefund("evt-1", 500, -1))
		at(t, closedAt+10*day)
		posts := api.posts
		for _, closed := range [][]string{nil, {"evt-1=not_refunded"}} {
			if _, reason := refundSale(rowAPI{api, row}, kv, links, askRefund("evt-2", 300, -1, closed...)); reason != "refund_not_sent" || api.posts != posts {
				t.Errorf("%s %q: told %q", row, closed, reason)
			}
		}
		if _, reason := refundSale(rowAPI{api, row}, kv, links, askRefund("evt-1", 500, -1)); reason != "outcome_unknown" || api.posts != posts {
			t.Errorf("%s, its own repeat: told %q", row, reason)
		}
	}
}

type rowAPI struct {
	stripeAPI
	row string
}

func (r rowAPI) call(method, path, form, idem string) ([]byte, int, bool) {
	if method == "GET" {
		return []byte(`{"object":"list","has_more":false,"data":[` + r.row + `]}`), 200, true
	}
	return r.stripeAPI.call(method, path, form, idem)
}

// legBroker is a till that binds every payment of a refund (v0.45.1 binds one
// only, and refuses the calls of a split refund).
type legBroker struct {
	id     string
	pis    []string // the payments of the running refund, in order
	next   int
	paid   map[string]int64
	made   map[string]bool
	drop   int // the next n refund calls get no answer and do nothing
	lose   int // ... are done and get no answer
	status int
	refuse string // the code of every refund call, nothing done
}

func (b *legBroker) tapRequest() ([]byte, int32) { return nil, -2 }

func (b *legBroker) providerCall(_, op string, body []byte) ([]byte, int32) {
	var req struct {
		Amount int64  `json:"amount_minor"`
		PI     string `json:"payment_intent_id"`
	}
	_ = json.Unmarshal(body, &req)
	if op == "session_status" {
		b.status++
		pi := req.PI
		if pi == "" {
			pi = b.pis[0]
		}
		for _, have := range b.pis {
			if have == pi {
				return fmt.Appendf(nil, `{"id":%q,"status":"succeeded","refunded_minor":%d}`, pi, b.paid[pi]), 1
			}
		}
		return []byte(`{"error":{"code":"foreign_payment"}}`), 1
	}
	if b.refuse != "" {
		return []byte(`{"error":{"code":"` + b.refuse + `"}}`), 1
	}
	pi := b.pis[b.next%len(b.pis)]
	b.next++
	if b.drop > 0 {
		b.drop--
		return []byte(`{"error":{"code":"offline"}}`), 1
	}
	if key := b.id + pi; !b.made[key] {
		b.made[key] = true
		b.paid[pi] += req.Amount
	}
	if b.lose > 0 {
		b.lose--
		return []byte(`{"error":{"code":"offline"}}`), 1
	}
	return []byte(`{"refund_id":"re_1","status":"succeeded"}`), 1
}

func (b *legBroker) refund(book refundBook, p eventPayload) string {
	b.id, b.next, b.pis = p.EventID, 0, nil
	for _, o := range p.OriginalPayments {
		b.pis = append(b.pis, o.TransactionRef)
	}
	_, reason := tapRefund(b, book, p)
	return reason
}

func splitTap(id string, a, b int64, closed ...string) eventPayload {
	p := askRefund(id, a+b, -1, closed...)
	p.OriginalPayments = []origPayment{askLeg("pi_A", 1250, a), askLeg("pi_B", 1250, b)}
	return p
}

func newLegBroker() *legBroker { return &legBroker{paid: map[string]int64{}, made: map[string]bool{}} }

// S4: one damaged record in the shop, and an older split refund.
func TestASplitTapRefundIsNotBlockedWithoutEnd(t *testing.T) {
	at(t, closedAt)
	b, book := newLegBroker(), newBook()
	book.blobs.put(openRefundBlob+"0123", []byte("{broken"))
	if reason := b.refund(book, splitTap("evt-0", 100, 100)); reason != "" || b.status != 0 {
		t.Errorf("a damaged record somewhere: %q, %d status calls", reason, b.status)
	}
	for _, closed := range [][]string{nil, {"evt-1=not_refunded"}} {
		b, book = newLegBroker(), newBook()
		at(t, closedAt)
		b.drop = 1
		if reason := b.refund(book, splitTap("evt-1", 500, 300)); reason != "outcome_unknown" {
			t.Fatalf("setup: %q", reason)
		}
		if reason := b.refund(book, splitTap("evt-2", 500, 300, closed...)); reason != "refund_not_sent" {
			t.Errorf("%q: at once: %q", closed, reason)
		}
		at(t, closedAt+20*60)
		if reason := b.refund(book, splitTap("evt-3", 400, 200, closed...)); reason != "" || b.paid["pi_A"] != 400 || b.paid["pi_B"] != 200 {
			t.Errorf("%q: never made: %q, paid %v", closed, reason, b.paid)
		}
		if reason := b.refund(book, splitTap("evt-4", 100, 100, closed...)); reason != "" {
			t.Errorf("%q: and the next one: %q", closed, reason)
		}
		b, book = newLegBroker(), newBook()
		at(t, closedAt)
		b.lose = 1
		b.refund(book, splitTap("evt-1", 500, 300))
		at(t, closedAt+20*60)
		for _, id := range []string{"evt-2", "evt-3"} {
			if reason := b.refund(book, splitTap(id, 400, 200, closed...)); reason != "refund_not_sent" || b.paid["pi_A"] != 500 || b.paid["pi_B"] != 0 {
				t.Errorf("%q: half of it was made: %q, paid %v", closed, reason, b.paid)
			}
		}
		if reason := b.refund(book, splitTap("evt-5", 400, 200, "evt-1=refunded")); reason != "" {
			t.Errorf("counted by the till: %q", reason)
		}
	}
}

// Today's till binds one payment. An older split, or one on another card, is
// cleared one payment at a time, by a refund to each card.
func TestAnOlderTapRefundIsClearedCardByCard(t *testing.T) {
	b, book := newLegBroker(), newBook()
	at(t, closedAt)
	b.drop = 1
	b.refund(book, splitTap("evt-1", 500, 300))
	at(t, closedAt+20*60)
	if reason := b.refund(book, askRefund("evt-2", 100, -1)); reason != "refund_not_sent" {
		t.Errorf("card B cannot be read: %q", reason)
	}
	if reason := b.refund(book, onPI(askRefund("evt-3", 100, -1), "pi_B")); reason != "" {
		t.Errorf("card A was cleared, card B can be read now: %q", reason)
	}
	if reason := b.refund(book, askRefund("evt-4", 100, -1)); reason != "" {
		t.Errorf("both cleared: %q", reason)
	}
	// S1 on this path: made on card A, then card B.
	b, book = newLegBroker(), newBook()
	at(t, closedAt)
	b.lose = 1
	b.refund(book, askRefund("evt-1", 500, -1))
	at(t, closedAt+20*60)
	if reason := b.refund(book, onPI(askRefund("evt-2", 500, -1), "pi_B")); reason != "refund_not_sent" || b.paid["pi_B"] != 0 {
		t.Errorf("another card of the sale: %q, paid %v", reason, b.paid)
	}
	if reason := b.refund(book, ofSale(onPI(askRefund("evt-3", 500, -1), "pi_C"), "sale-2")); reason != "" {
		t.Errorf("another sale: %q", reason)
	}
}

// A tap refund that names no payment was never sent (the till binds none), so it
// says nothing about other sales.
func TestATapRecordWithoutAPaymentStopsNoOtherSale(t *testing.T) {
	at(t, closedAt)
	b, book := newLegBroker(), newBook()
	b.paid["pi_A"] = 400
	book.write(openRefund{ID: "evt-0", Broker: true, Sale: "sale-9", Amount: 100, At: closedAt - day})
	if reason := b.refund(book, askRefund("evt-1", 100, -1)); reason != "" {
		t.Errorf("another sale: %q", reason)
	}
	book.write(openRefund{ID: "evt-2", Broker: true, Sale: "sale-1", Amount: 100, At: closedAt - day})
	if reason := b.refund(book, askRefund("evt-3", 100, -1)); reason != "refund_not_sent" {
		t.Errorf("its own sale: %q", reason)
	}
}

// Of an older split the first half was made, and the total before it is known
// for one payment only: it proves nothing about the other.
func TestABrokerTotalOfOnePaymentProvesNothingOfAnother(t *testing.T) {
	at(t, closedAt)
	b, book := newLegBroker(), newBook()
	before := int64(500)
	b.paid["pi_A"], b.paid["pi_B"] = 500, 300
	book.write(openRefund{ID: "evt-1", Broker: true, Sale: "sale-1", PIs: []string{"pi_A", "pi_B"}, Before: &before, At: closedAt - day})
	if reason := b.refund(book, splitTap("evt-2", 100, 100)); reason != "refund_not_sent" {
		t.Errorf("told %q", reason)
	}
	// A broker that answers about another payment than the one asked.
	if _, ok := tapRefunded(&cloudBroker{}, "pi_B"); ok {
		t.Error("the total of pi_A was taken for pi_B")
	}
}

// A repeat of a split refund whose answer was lost stays unknown, whatever else
// is open and whatever refuses it now.
func TestARepeatOfASplitTapRefundStaysUnknown(t *testing.T) {
	at(t, closedAt)
	b, book := newLegBroker(), newBook()
	b.lose = 1
	b.refund(book, splitTap("evt-1", 500, 300))
	book.write(openRefund{ID: "evt-0", Broker: true, Sale: "sale-1", PIs: []string{"pi_C"}, At: closedAt})
	b.refuse = "not_onboarded"
	if reason := b.refund(book, splitTap("evt-1", 500, 300)); reason != "outcome_unknown" {
		t.Errorf("refused: %q", reason)
	}
	b.refuse = ""
	if reason := b.refund(book, splitTap("evt-1", 500, 300)); reason != "" || b.paid["pi_A"] != 500 || b.paid["pi_B"] != 300 {
		t.Errorf("%q, paid %v", reason, b.paid)
	}
}

// Nothing else makes the plugin look: no record, and long after the update.
func TestADecisionAloneMakesItLook(t *testing.T) {
	at(t, closedAt)
	api := newLedger(map[string]int64{"pi_A": 1250})
	kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
	links.blobs.put(marksSinceBlob, []byte("1"))
	api.oldRefund("pi_A", 100, closedAt-day)
	if _, reason := refundSale(api, kv, links, askRefund("evt-2", 300, 0, "evt-1=not_refunded")); reason != "refund_not_sent" || api.posts != 0 {
		t.Errorf("told %q, %d sent", reason, api.posts)
	}
}

// S5.1: till v0.45.1 sends no decision. An older open tap refund, then a split.
func TestASplitTapRefundBesideAnOlderOneSendsNothing(t *testing.T) {
	at(t, closedAt)
	b, book := newLegBroker(), newBook()
	b.lose = 1
	b.refund(book, askRefund("evt-1", 500, -1))
	for _, now := range []int64{closedAt + 60, closedAt + 20*60, closedAt + 10*day} {
		at(t, now)
		b.next = 0
		if reason := b.refund(book, splitTap("evt-2", 400, 200)); reason != "refund_not_sent" || b.next != 0 || b.paid["pi_A"] != 500 || b.paid["pi_B"] != 0 {
			t.Errorf("told %q, %d refund calls, paid %v", reason, b.next, b.paid)
		}
	}
}

// S5.2: Stripe answers 200 and there is no list in it.
func TestAnAnswerWithoutAListIsNotRead(t *testing.T) {
	for _, body := range []string{`{}`, `{"data":null}`, `{"object":"list","has_more":false}`} {
		at(t, closedAt)
		api := newLedger(map[string]int64{"pi_A": 1250})
		kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
		api.script = []string{"lost"}
		refundSale(api, kv, links, askRefund("evt-1", 500, -1))
		at(t, closedAt+10*day)
		posts := api.posts
		for _, closed := range [][]string{nil, {"evt-1=not_refunded"}} {
			if _, reason := refundSale(bodyAPI{api, body}, kv, links, askRefund("evt-2", 300, -1, closed...)); reason != "refund_not_sent" || api.posts != posts {
				t.Errorf("%s %q: told %q", body, closed, reason)
			}
		}
		if _, reason := refundSale(bodyAPI{api, body}, kv, links, askRefund("evt-1", 500, -1)); reason != "outcome_unknown" || api.posts != posts {
			t.Errorf("%s, its own repeat: told %q", body, reason)
		}
	}
}

type bodyAPI struct {
	stripeAPI
	list string
}

func (b bodyAPI) call(method, path, form, idem string) ([]byte, int, bool) {
	if method == "GET" {
		return []byte(b.list), 200, true
	}
	return b.stripeAPI.call(method, path, form, idem)
}

// S5.3: the older tap refund was shown as not made, and later there is money at
// Stripe that the till has not booked. The decision is checked on every call.
func TestATapRefundShownAsNotMadeIsCheckedAgain(t *testing.T) {
	at(t, closedAt)
	b, book := newLegBroker(), newBook()
	b.drop = 1
	b.refund(book, askRefund("evt-1", 500, 0))
	at(t, closedAt+20*60)
	if reason := b.refund(book, askRefund("evt-2", 300, 0, "evt-1=not_refunded")); reason != "" {
		t.Fatalf("not made: %q", reason)
	}
	if reason := b.refund(book, askRefund("evt-3", 100, 300, "evt-1=not_refunded")); reason != "" {
		t.Fatalf("all that Stripe shows is booked: %q", reason)
	}
	b.paid["pi_A"] += 500 // it turns up after all
	b.next = 0
	if reason := b.refund(book, askRefund("evt-4", 100, 400, "evt-1=not_refunded")); reason != "refund_not_sent" || b.next != 0 {
		t.Errorf("told %q", reason)
	}
}
