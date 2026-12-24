package main

import (
	"encoding/json"
	"fmt"
	"testing"
)

// A refund whose result is not known must never be reported as refused: the
// till unlocks the sale on any reason but the three below (refundDeclineKey in
// universal-till refund_page.go), gives the next try a new id, and a new id is
// a second refund. Against a fake of Stripe's documented behaviour.

// till is the till's side of that rule for one sale.
type till struct {
	t       *testing.T
	refund  func(p eventPayload) (string, string)
	id      int
	open    bool // the refund is locked to the current id
	done    bool
	reasons []string
}

func mayHaveMoved(reason string) bool {
	return reason == "refund_outcome_unknown" || reason == "outcome_unknown" || reason == "refund_partial"
}

// tap is one press on Refund.
func (l *till) tap(p eventPayload) {
	if l.done {
		return
	}
	if !l.open {
		l.id++
	}
	p.EventID = "evt-" + string(rune('0'+l.id))
	_, reason := l.refund(p)
	l.reasons = append(l.reasons, reason)
	l.done, l.open = reason == "", mayHaveMoved(reason)
}

func askLeg(ref string, amount, refund int64) origPayment {
	return origPayment{TransactionRef: ref, Amount: amount, RefundAmount: &refund}
}

func refundShapes() map[string]eventPayload {
	return map[string]eventPayload{
		"full":    refundEvent(1250, origPayment{TransactionRef: "pi_A", Amount: 1250}),
		"partial": refundEvent(500, origPayment{TransactionRef: "pi_A", Amount: 1250}),
		"split":   refundEvent(900, askLeg("pi_A", 1250, 500), askLeg("pi_B", 1250, 400)),
		// Older tills name no amount per payment: the plugin picks one.
		"old split": refundEvent(500, origPayment{TransactionRef: "pi_A", Amount: 1250}, origPayment{TransactionRef: "pi_B", Amount: 1250}),
	}
}

func TestARefundIsPaidOnceWhateverHappensToTheAnswer(t *testing.T) {
	for shape, p := range refundShapes() {
		for name, script := range map[string][]string{
			"lost answer":                {"lost"},
			"request lost":               {"drop"},
			"5xx, refunded":              {"500done"},
			"5xx, not refunded":          {"500"},
			"429":                        {"429"},
			"409":                        {"409"},
			"second leg lost":            {"ok", "lost"},
			"second leg 5xx, refunded":   {"ok", "500done"},
			"lost, then the key revoked": {"lost", "401"},
			"lost, then 429":             {"lost", "429"},
			"5xx twice":                  {"500done", "500done"},
		} {
			api := newLedger(map[string]int64{"pi_A": 1250, "pi_B": 1250})
			api.script = script
			kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
			l := &till{t: t, refund: func(p eventPayload) (string, string) { return refundSale(api, kv, links, p) }}
			for range 4 {
				l.tap(p)
			}
			paid := api.refunded["pi_A"] + api.refunded["pi_B"]
			if paid > p.Amount {
				t.Errorf("%s, %s: PAID %d for a refund of %d, the till was told %q", shape, name, paid, p.Amount, l.reasons)
			}
			if l.done && paid != p.Amount {
				t.Errorf("%s, %s: reported done with %d of %d", shape, name, paid, p.Amount)
			}
			if name != "5xx, not refunded" && !l.done {
				t.Errorf("%s, %s: never finished: %q", shape, name, l.reasons)
			}
		}
	}
}

func TestRefundWithoutAClearAnswerIsUnknown(t *testing.T) {
	p := refundShapes()["partial"]
	p.EventID = "evt-1"
	for _, step := range []string{"lost", "drop", "500", "500done", "409", "429"} {
		api := newLedger(map[string]int64{"pi_A": 1250})
		api.script = []string{step}
		if _, reason := refundSale(api, memKV{}, linkStore{blobs: newFakeBlobs()}, p); reason != "outcome_unknown" {
			t.Errorf("%s: %q", step, reason)
		}
	}
	for body, want := range map[string]string{
		`{"id":"re_1","status":"requires_action"}`: "outcome_unknown", // made, not finished
		`<html>`:                                 "outcome_unknown",
		`{"error":{"type":"idempotency_error"}}`: "outcome_unknown", // this key was used before
		`{"id":"re_1","status":"failed"}`:        "refund_denied",
		`{"error":{"code":"charge_disputed"}}`:   "refund_denied",
	} {
		api := &refundAPI{answers: map[string]string{"pi_A": body}}
		if _, reason := refundSale(api, memKV{}, linkStore{blobs: newFakeBlobs()}, p); reason != want {
			t.Errorf("%s: %q, want %q", body, reason, want)
		}
	}
}

// Stripe forgets a key after 24 hours or more. The same refund, pressed the
// next day, must find the first one instead of paying again.
func TestSameRefundAfterStripeForgotTheKey(t *testing.T) {
	for shape, p := range refundShapes() {
		api := newLedger(map[string]int64{"pi_A": 1250, "pi_B": 1250})
		api.script = []string{"lost"}
		kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
		p.EventID = "evt-1"
		refundSale(api, kv, links, p)
		clear(api.byKey)
		_, reason := refundSale(api, kv, links, p)
		if paid := api.refunded["pi_A"] + api.refunded["pi_B"]; reason != "" || paid != p.Amount {
			t.Errorf("%s: %q, paid %d of %d", shape, reason, paid, p.Amount)
		}
	}
}

// After an unknown result nothing is sent until Stripe's own list was read.
func TestNoSecondRequestWhileTheFirstCannotBeLookedUp(t *testing.T) {
	for _, getErr := range []int{-1, 401, 403, 500} {
		api := newLedger(map[string]int64{"pi_A": 1250})
		api.script = []string{"lost"}
		kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
		p := refundShapes()["partial"]
		p.EventID = "evt-1"
		refundSale(api, kv, links, p)
		api.getErr = getErr
		if _, reason := refundSale(api, kv, links, p); reason != "outcome_unknown" || api.posts != 1 {
			t.Errorf("list answers %d: %q, %d requests", getErr, reason, api.posts)
		}
	}
}

// The till's process or the plugin was killed in the middle: the refund was
// written down before it was sent.
func TestRefundIsWrittenDownBeforeItIsSent(t *testing.T) {
	kv, blobs := memKV{}, newFakeBlobs()
	book := refundBook{kv: kv, blobs: blobs}
	api := peekAPI{newLedger(map[string]int64{"pi_A": 1250}), func() {
		if open, err := book.isOpen("evt-1"); !open || err != nil {
			t.Error("sent before it was written down")
		}
	}}
	p := refundShapes()["partial"]
	p.EventID = "evt-1"
	if _, reason := refundSale(api, kv, linkStore{blobs: blobs}, p); reason != "" {
		t.Fatal(reason)
	}
	if open, _ := book.isOpen("evt-1"); open {
		t.Fatal("still open")
	}
}

type peekAPI struct {
	inner stripeAPI
	peek  func()
}

func (a peekAPI) call(method, path, form, idem string) ([]byte, int, bool) {
	a.peek()
	return a.inner.call(method, path, form, idem)
}

// A refusal before the refund code runs (no key, a bad host credential) says
// nothing about the earlier try either.
func TestRefusalAfterAnUnknownRefundStaysUnknown(t *testing.T) {
	book := newBook()
	book.begin(openRefund{ID: "evt-1"})
	for in, want := range map[string]string{"no_secret_key": "outcome_unknown", "refund_partial": "refund_partial"} {
		if got := book.decline("evt-1", in); got != want {
			t.Errorf("%s: %q", in, got)
		}
	}
	if got := book.decline("evt-2", "no_secret_key"); got != "no_secret_key" {
		t.Errorf("another refund: %q", got)
	}
}

// A manager's Retry of a reversal uses a new id by design. It returns the
// whole payment, so Stripe refuses a second one.
func TestReversalRetriedUnderANewIDIsPaidOnce(t *testing.T) {
	api := newLedger(map[string]int64{"pi_A": 1250})
	api.script = []string{"lost"}
	kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
	p := eventPayload{Reversal: true, Amount: 1250, AuthorizeRequestID: "a", OriginalPayments: []origPayment{{TransactionRef: "pi_A", Amount: 1250}}}
	for _, id := range []string{"reversal:a", "reversal:a:2", "reversal:a:3"} {
		p.EventID = id
		refundSale(api, kv, links, p)
	}
	if api.refunded["pi_A"] != 1250 {
		t.Fatalf("paid %d", api.refunded["pi_A"])
	}
}

// cloudBroker is the cloud's refund op as ut-cloud internal/stripeconnect
// payments.go does it: one refund per refund_key, found again in Stripe's list.
// The till derives the key from the refund's id.
type cloudBroker struct {
	brokerAPI
	key      func() string
	script   []string
	made     map[string]bool
	paid     int64
	noStatus bool
}

func (b *cloudBroker) providerCall(_, op string, body []byte) ([]byte, int32) {
	if op == "session_status" {
		if b.noStatus {
			return []byte(`{"error":{"code":"payment_not_found"}}`), 1
		}
		return fmt.Appendf(nil, `{"id":"pi_A","status":"succeeded","refunded_minor":%d}`, b.paid), 1
	}
	var req struct {
		Amount int64 `json:"amount_minor"`
	}
	_ = json.Unmarshal(body, &req)
	step := "ok"
	if len(b.script) > 0 {
		step, b.script = b.script[0], b.script[1:]
	}
	if step != "ok" && step != "offline, done" && step != "provider_unavailable, done" && step != "host error, done" {
		return []byte(`{"error":{"code":"` + step + `"}}`), 1
	}
	if !b.made[b.key()] {
		if b.paid+req.Amount > 1250 { // more than what is left of the payment
			return []byte(`{"error":{"code":"refund_exceeds"}}`), 1
		}
		b.made[b.key()] = true
		b.paid += req.Amount
	}
	switch step {
	case "offline, done":
		return []byte(`{"error":{"code":"offline"}}`), 1
	case "provider_unavailable, done":
		return []byte(`{"error":{"code":"provider_unavailable"}}`), 1
	case "host error, done":
		return nil, -3
	}
	return []byte(`{"refund_id":"re_1","status":"succeeded"}`), 1
}

func TestABrokerRefundIsPaidOnceWhateverHappensToTheAnswer(t *testing.T) {
	for _, script := range [][]string{
		{"offline, done"}, {"provider_unavailable, done"}, {"host error, done"}, {"provider_unavailable"}, {"provider_busy"},
		{"internal_error"}, {"http_502"}, {"failed"}, {"response_too_large"},
		{"offline, done", "not_onboarded"}, {"offline, done", "device_role_forbidden"}, {"offline, done", "refund_limit_exceeded"},
	} {
		for _, amount := range []int64{1250, 500} {
			book := newBook()
			l := &till{t: t}
			b := &cloudBroker{script: script, made: map[string]bool{}, key: func() string { return string(rune('0' + l.id)) }}
			l.refund = func(p eventPayload) (string, string) { return tapRefund(b, book, p) }
			for range 4 {
				l.tap(refundEvent(amount, origPayment{TransactionRef: "pi_A", Amount: 1250}))
			}
			if !l.done || b.paid != amount {
				t.Errorf("%q: PAID %d for a refund of %d, the till was told %q", script, b.paid, amount, l.reasons)
			}
		}
	}
}

func TestBrokerRefundAnswers(t *testing.T) {
	for answer, want := range map[string]string{
		`{"refund_id":"re_1","status":"failed"}`:          "refund_denied",
		`{"refund_id":"re_1","status":"canceled"}`:        "refund_denied",
		`{"refund_id":"re_1","status":"requires_action"}`: "outcome_unknown",
		`{"refund_id":"re_1","status":"pending"}`:         "",
		`{"status":"succeeded"}`:                          "outcome_unknown",
		`{"error":{"code":"idempotency_mismatch"}}`:       "outcome_unknown", // a refund under this key exists
		`{"error":{"code":"some_new_code"}}`:              "outcome_unknown",
		`{"error":{"code":"refund_exceeds"}}`:             "refund_denied",
		`{"error":{"code":"not_onboarded"}}`:              "refund_not_sent",
	} {
		b, _ := newBroker()
		b.refundAns = []string{answer}
		if _, reason := tapRefund(b, newBook(), eventPayload{Amount: 500, EventID: "e"}); reason != want {
			t.Errorf("%s: %q, want %q", answer, reason, want)
		}
	}
}

// ---- the record of open refunds (v1.14.2) ----

func partialRefund(id string) eventPayload {
	p := refundShapes()["partial"]
	p.EventID = id
	return p
}

// Nothing can be written down: nothing is sent. The till's next try, with a new
// id, is then the first one that pays.
func TestRefundThatCannotBeWrittenDownIsNotSent(t *testing.T) {
	for name, break_ := range map[string]func(b *fakeBlobs){
		"quota": func(b *fakeBlobs) { b.quota = 0 },
		"none":  nil,
	} {
		api := newLedger(map[string]int64{"pi_A": 1250})
		blobs := newFakeBlobs()
		links := linkStore{blobs: blobs}
		if break_ == nil {
			links = linkStore{}
		} else {
			break_(blobs)
		}
		if _, reason := refundSale(api, memKV{}, links, partialRefund("evt-1")); reason != "refund_not_sent" || api.posts != 0 || mayHaveMoved(reason) {
			t.Errorf("%s: %q, %d requests", name, reason, api.posts)
		}
		b, _ := newBroker()
		b.refundAns = []string{`{"refund_id":"re_1"}`}
		if _, reason := tapRefund(b, refundBook{kv: memKV{}, blobs: links.blobs}, partialRefund("evt-1")); reason != "refund_not_sent" || len(b.calls) != 0 {
			t.Errorf("%s, broker: %q, %v", name, reason, b.calls)
		}
	}
}

// The record cannot be read, so nobody knows whether an earlier try is open.
// Nothing is sent, and the sale is not unlocked.
func TestUnreadableRecordIsUnknownAndSendsNothing(t *testing.T) {
	for name, set := range map[string]func(kv memKV, b *fakeBlobs){
		"blob store": func(_ memKV, b *fakeBlobs) { b.deny = true },
		"open, then not readable": func(kv memKV, b *fakeBlobs) {
			refundBook{kv: kv, blobs: b}.begin(openRefund{ID: "evt-1"})
			b.deny = true
		},
	} {
		api, kv, blobs := newLedger(map[string]int64{"pi_A": 1250}), memKV{}, newFakeBlobs()
		set(kv, blobs)
		if _, reason := refundSale(api, kv, linkStore{blobs: blobs}, partialRefund("evt-1")); reason != "outcome_unknown" || api.posts != 0 {
			t.Errorf("%s: %q, %d requests", name, reason, api.posts)
		}
		if got := (refundBook{kv: kv, blobs: blobs}).decline("evt-1", "no_secret_key"); got != "outcome_unknown" {
			t.Errorf("%s: decline %q", name, got)
		}
	}
}

// A retry of an open refund is not stopped by a full store: it is written down.
func TestOpenRefundIsRetriedWithAFullStore(t *testing.T) {
	api, kv, blobs := newLedger(map[string]int64{"pi_A": 1250}), memKV{}, newFakeBlobs()
	api.script = []string{"lost"}
	refundSale(api, kv, linkStore{blobs: blobs}, partialRefund("evt-1"))
	blobs.quota = 0
	if _, reason := refundSale(api, kv, linkStore{blobs: blobs}, partialRefund("evt-1")); reason != "" || api.refunded["pi_A"] != 500 {
		t.Fatalf("%q, paid %d", reason, api.refunded["pi_A"])
	}
}

// Every open refund has its own record: many of them, or two at once, never
// push one out.
func TestOpenRefundsDoNotPushEachOtherOut(t *testing.T) {
	book := newBook()
	for i := range 200 {
		if _, reason := book.begin(openRefund{ID: fmt.Sprintf("evt-%d", i)}); reason != "" {
			t.Fatal(reason)
		}
	}
	for i := range 200 {
		if open, err := book.isOpen(fmt.Sprintf("evt-%d", i)); !open || err != nil {
			t.Fatalf("evt-%d is gone", i)
		}
	}
	// Two at once: the second begins and ends while the first is being sent.
	kv, blobs := memKV{}, newFakeBlobs()
	done := false
	outer := newLedger(map[string]int64{"pi_A": 1250})
	outer.script = []string{"lost"}
	api := peekAPI{outer, func() {
		if !done {
			done = true
			refundSale(newLedger(map[string]int64{"pi_A": 1250}), kv, linkStore{blobs: blobs}, partialRefund("evt-2"))
		}
	}}
	refundSale(api, kv, linkStore{blobs: blobs}, partialRefund("evt-1"))
	if open, _ := (refundBook{kv: kv, blobs: blobs}).isOpen("evt-1"); !open {
		t.Fatal("the other refund closed this one")
	}
}

// The record is marked as settled before it is deleted, so one that stays is
// neither open nor taken for a later refund.
func TestASettledRecordThatCannotBeDeletedIsNotOpen(t *testing.T) {
	kv, blobs := memKV{}, newFakeBlobs()
	blobs.denyDel = true
	book := refundBook{kv: kv, blobs: blobs}
	links := linkStore{blobs: blobs}
	api := newLedger(map[string]int64{"pi_A": 100})
	_, reason := refundSale(api, kv, links, partialRefund("evt-0"))
	if got := book.decline("evt-0", reason); got != "refund_denied" {
		t.Errorf("refused: %q, told %q", reason, got)
	}
	api = newLedger(map[string]int64{"pi_A": 1250})
	id := "evt-3"
	b := &cloudBroker{made: map[string]bool{}, key: func() string { return id }}
	for _, next := range []string{"evt-1", "evt-2"} { // two equal refunds, both meant
		if _, reason := refundSale(api, kv, links, partialRefund(next)); reason != "" {
			t.Errorf("%s: %q", next, reason)
		}
	}
	for _, id = range []string{"evt-3", "evt-4"} {
		if _, reason := tapRefund(b, book, partialRefund(id)); reason != "" {
			t.Errorf("%s: %q", id, reason)
		}
	}
	if api.refunded["pi_A"] != 1000 || b.paid != 1000 {
		t.Errorf("paid %d and %d of 1000", api.refunded["pi_A"], b.paid)
	}
}

func TestOpenRefundWithoutAReferenceStaysUnknown(t *testing.T) {
	p := eventPayload{Amount: 500, OriginalSaleID: "sale-1", EventID: "evt-1"}
	kv, blobs := memKV{}, newFakeBlobs()
	api := newLedger(nil)
	if _, reason := refundSale(api, kv, linkStore{blobs: blobs}, p); reason != "unknown_original_payment" {
		t.Fatalf("first try: %q", reason)
	}
	refundBook{kv: kv, blobs: blobs}.begin(openRefund{ID: "evt-1"})
	if _, reason := refundSale(api, kv, linkStore{blobs: blobs}, p); reason != "outcome_unknown" {
		t.Fatalf("retry: %q", reason)
	}
}

func TestBrokerHostRefusals(t *testing.T) {
	for _, c := range []struct {
		rc      int32
		earlier bool
		want    string
	}{{-2, false, "refund_not_sent"}, {-2, true, "outcome_unknown"}, {-3, false, "outcome_unknown"}, {-3, true, "outcome_unknown"}} {
		b, _ := newBroker()
		b.refundRC = c.rc
		book := newBook()
		if c.earlier {
			book.write(openRefund{ID: "evt-1", Broker: true, Sent: true})
		}
		if _, reason := tapRefund(b, book, partialRefund("evt-1")); reason != c.want {
			t.Errorf("host code %d, earlier %v: %q, want %q", c.rc, c.earlier, reason, c.want)
		}
	}
}

// ---- refunds without our mark ----

const day = 24 * 3600

// Sent by v1.14.0, which marked nothing and wrote nothing down; the till knows
// only that it is open, and Stripe has forgotten the key.
func TestRefundLeftUnknownByAnOlderVersionIsNotPaidAgain(t *testing.T) {
	for shape, p := range refundShapes() {
		at(t, 1_800_000_000)
		api := newLedger(map[string]int64{"pi_A": 1250, "pi_B": 1250})
		first := p.Amount
		if shape == "split" {
			first = 500
		}
		api.oldRefund("pi_A", first, 1_800_000_000-2*day)
		kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
		p.EventID = "evt-1"
		for range 3 {
			if _, reason := refundSale(api, kv, links, p); !mayHaveMoved(reason) || api.posts != 0 {
				t.Errorf("%s: %q, %d requests", shape, reason, api.posts)
			}
		}
	}
}

// A refund made in the Dashboard must not lock a sale for ever: only one that
// an older version of this plugin can have made counts.
func TestDashboardRefundDoesNotLockTheSale(t *testing.T) {
	const upgraded = 1_800_000_000
	for name, c := range map[string]struct {
		created, tried int64
		locked         bool
	}{
		"before the upgrade, recent":             {upgraded - 2*day, upgraded + 3600, true},
		"more than 3 days before":                {upgraded - 4*day, upgraded + 3600, false},
		"clock differs a little":                 {upgraded + 3600, upgraded + 7200, true},
		"after the upgrade":                      {upgraded + 3*day, upgraded + 4*day, false},
		"before the upgrade, tried a week later": {upgraded - 2*day, upgraded + 7*day, false},
	} {
		api := newLedger(map[string]int64{"pi_A": 1250, "pi_Z": 100})
		kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
		at(t, upgraded) // the first refund of this version marks the day
		refundSale(api, kv, links, eventPayload{Amount: 100, EventID: "evt-0", OriginalPayments: []origPayment{{TransactionRef: "pi_Z", Amount: 100}}})
		api.oldRefund("pi_A", 500, c.created)
		at(t, c.tried)
		api.script = []string{"drop"}
		refundSale(api, kv, links, partialRefund("evt-1")) // offline once
		_, reason := refundSale(api, kv, links, partialRefund("evt-1"))
		if locked := reason == "outcome_unknown"; locked != c.locked || !locked && (reason != "" || api.refunded["pi_A"] != 1000) {
			t.Errorf("%s: %q, refunded %d in all", name, reason, api.refunded["pi_A"])
		}
	}
	// Another amount is never this refund.
	at(t, upgraded)
	api := newLedger(map[string]int64{"pi_A": 1250})
	api.oldRefund("pi_A", 499, upgraded-day)
	if _, reason := refundSale(api, memKV{}, linkStore{blobs: newFakeBlobs()}, partialRefund("evt-1")); reason != "" {
		t.Errorf("another amount: %q", reason)
	}
}

// The extra question before a first refund ends days after the upgrade, and
// a wrong key is still a plain refusal.
func TestFirstRefundLooksUpOnlyNearTheUpgrade(t *testing.T) {
	api := newLedger(map[string]int64{"pi_A": 1250})
	kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
	at(t, 1_800_000_000)
	refundSale(api, kv, links, partialRefund("evt-1"))
	if api.gets != 1 {
		t.Fatalf("%d lookups on the day", api.gets)
	}
	at(t, 1_800_000_000+5*day)
	refundSale(api, kv, links, partialRefund("evt-2"))
	if api.gets != 1 || api.refunded["pi_A"] != 1000 {
		t.Fatalf("%d lookups after 5 days", api.gets)
	}
	for status, want := range map[int]string{401: "invalid_secret_key", 403: "refund_not_sent", 500: "outcome_unknown", -1: "outcome_unknown"} {
		api := newLedger(map[string]int64{"pi_A": 1250})
		api.getErr = status
		if _, reason := refundSale(api, memKV{}, linkStore{blobs: newFakeBlobs()}, partialRefund("evt-1")); reason != want || api.posts != 0 {
			t.Errorf("list answers %d: %q, %d requests", status, reason, api.posts)
		}
	}
}

// ---- a new id while an older refund is still open ----

// The till closed the unknown refund (a restart, or a manager), recorded
// nothing, and asks again under a new id.
func TestANewRefundFirstSettlesTheOpenOne(t *testing.T) {
	for _, c := range []struct {
		name, lost     string
		second         int64
		wantPaid       int64
		thenAgain      int64
		wantPaidAtLast int64
	}{
		{"it was made: that is this refund", "lost", 500, 500, 500, 1000},
		{"it was not made: pay now", "drop", 500, 500, 500, 1000},
		{"another amount: not the same refund", "lost", 300, 800, 300, 1100},
	} {
		api := newLedger(map[string]int64{"pi_A": 1250})
		kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
		api.script = []string{c.lost}
		refundSale(api, kv, links, partialRefund("evt-1"))
		ask := func(id string, amount int64) {
			t.Helper()
			p := partialRefund(id)
			p.Amount = amount
			if _, reason := refundSale(api, kv, links, p); reason != "" {
				t.Errorf("%s: %s: %q", c.name, id, reason)
			}
		}
		ask("evt-2", c.second)
		if api.refunded["pi_A"] != c.wantPaid {
			t.Errorf("%s: paid %d, want %d", c.name, api.refunded["pi_A"], c.wantPaid)
		}
		ask("evt-2", c.second) // its answer was lost on the way to the till
		if api.refunded["pi_A"] != c.wantPaid {
			t.Errorf("%s, asked twice: paid %d, want %d", c.name, api.refunded["pi_A"], c.wantPaid)
		}
		ask("evt-3", c.thenAgain) // a real second refund is paid
		if api.refunded["pi_A"] != c.wantPaidAtLast {
			t.Errorf("%s, one more: paid %d, want %d", c.name, api.refunded["pi_A"], c.wantPaidAtLast)
		}
	}
}

func TestANewRefundFirstSettlesTheOneFromV1141(t *testing.T) {
	at(t, 1_800_000_000)
	api, kv, blobs := newLedger(map[string]int64{"pi_A": 1250}), memKV{}, newFakeBlobs()
	api.script = []string{"lost"}
	refundSale(api, kv, linkStore{blobs: blobs}, partialRefund("evt-1"))
	clear(blobs.m)
	kv["refunds_open"] = `["evt-1"]`
	if _, reason := refundSale(api, kv, linkStore{blobs: blobs}, partialRefund("evt-2")); reason != "" || api.refunded["pi_A"] != 500 {
		t.Fatalf("%q, paid %d", reason, api.refunded["pi_A"])
	}
}

// The open one cannot be settled now: nothing is sent, and this id stays free.
func TestANewRefundWaitsWhileTheOpenOneCannotBeSettled(t *testing.T) {
	at(t, 1_800_000_000)
	api, kv, blobs := newLedger(map[string]int64{"pi_A": 1250, "pi_Z": 100}), memKV{}, newFakeBlobs()
	links := linkStore{blobs: blobs}
	api.script = []string{"lost"}
	refundSale(api, kv, links, partialRefund("evt-1"))
	at(t, 1_800_000_000+40*day) // no lookup because of the upgrade any more
	posts := api.posts
	api.getErr = 500
	if _, reason := refundSale(api, kv, links, partialRefund("evt-2")); reason != "refund_not_sent" || api.posts != posts {
		t.Errorf("list not readable: %q", reason)
	}
	z := eventPayload{Amount: 100, EventID: "evt-z", OriginalPayments: []origPayment{{TransactionRef: "pi_Z", Amount: 100}}}
	if _, reason := refundSale(api, kv, links, z); reason != "" {
		t.Errorf("another payment is not held up: %q", reason)
	}
	api.getErr = 0
	blobs.denyList = true
	if _, reason := refundSale(api, kv, links, partialRefund("evt-3")); reason != "refund_not_sent" {
		t.Errorf("records not readable: %q", reason)
	}
	blobs.denyList = false
	if _, reason := refundSale(api, kv, links, partialRefund("evt-4")); reason != "" || api.refunded["pi_A"] != 500 {
		t.Errorf("at last: %q, paid %d", reason, api.refunded["pi_A"])
	}
}

// Two parts of one split refund, paid back later one by one.
func TestEachPartOfAnOpenRefundIsUsedOnce(t *testing.T) {
	api := newLedger(map[string]int64{"pi_A": 1250, "pi_B": 1250})
	kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
	p := refundShapes()["split"]
	p.EventID = "evt-1"
	api.script = []string{"ok", "lost"}
	if _, reason := refundSale(api, kv, links, p); reason != "refund_partial" {
		t.Fatal(reason)
	}
	paid := api.refunded["pi_A"] + api.refunded["pi_B"]
	p.EventID = "evt-2"
	if _, reason := refundSale(api, kv, links, p); reason != "" || api.refunded["pi_A"]+api.refunded["pi_B"] != paid {
		t.Fatalf("%q, paid %v", reason, api.refunded)
	}
}

func TestANewBrokerRefundFirstSettlesTheOpenOne(t *testing.T) {
	for name, c := range map[string]struct {
		script   string
		wantPaid int64
	}{
		"it was made":     {"offline, done", 500},
		"it was not made": {"offline", 500},
	} {
		id := "evt-1"
		b := &cloudBroker{made: map[string]bool{}, script: []string{c.script}, key: func() string { return id }}
		book := newBook()
		tapRefund(b, book, partialRefund(id))
		for _, id = range []string{"evt-2", "evt-2"} {
			if _, reason := tapRefund(b, book, partialRefund(id)); reason != "" || b.paid != c.wantPaid {
				t.Errorf("%s: %q, paid %d", name, reason, b.paid)
			}
		}
		id = "evt-3"
		if _, reason := tapRefund(b, book, partialRefund(id)); reason != "" || b.paid != c.wantPaid+500 {
			t.Errorf("%s, a real second refund: %q, paid %d", name, reason, b.paid)
		}
	}
}

// ---- the storage fallback ----

func TestStorageFallbackIsNotHiddenByAnOlderValue(t *testing.T) {
	raw, blobs := newCapKV(), newFakeBlobs()
	kv := overflowKV{raw: raw, blobs: blobs}
	step := func(name, v string) {
		t.Helper()
		if err := kv.put("k", []byte(v)); err != nil || kv.get("k") != v {
			t.Errorf("%s: %v, read %q, want %q", name, err, kv.get("k"), v)
		}
	}
	step("storage", "1")
	raw.failAll = true
	step("storage refuses", "2")
	raw.failAll = false
	step("storage works again", "3")
	raw.failAll = true
	step("refuses again", "4")
	raw.failAll, blobs.denyDel = false, true
	step("the old blob cannot be removed", "5")
}

// v1.14.1 wrote its list to the blob when storage refused; an older list in
// storage hid it.
func TestTheListFromV1141IsReadFromBothPlaces(t *testing.T) {
	kv, blobs := memKV{"refunds_open": `["evt-1"]`}, newFakeBlobs()
	blobs.m["kv-refunds_open"] = []byte(`["evt-1","evt-2"]`)
	book := refundBook{kv: kv, blobs: blobs}
	for _, id := range []string{"evt-1", "evt-2"} {
		if open, err := book.isOpen(id); !open || err != nil {
			t.Errorf("%s: %v %v", id, open, err)
		}
		book.end(id)
		if open, _ := book.isOpen(id); open {
			t.Errorf("%s stays open", id)
		}
	}
}

// ---- a split refund with one part done ----

func TestAHalfDoneSplitRefundIsNotUnlockedByTheRetry(t *testing.T) {
	kv, blobs := memKV{}, newFakeBlobs()
	book := refundBook{kv: kv, blobs: blobs}
	api := newLedger(map[string]int64{"pi_A": 1250, "pi_B": 1250})
	api.script = []string{"ok", "drop"}
	p := refundShapes()["split"]
	p.EventID = "evt-1"
	if _, reason := refundSale(api, kv, linkStore{blobs: blobs}, p); reason != "refund_partial" {
		t.Fatal(reason)
	}
	for _, early := range []string{"no_secret_key", "invalid_host_credential"} { // before the refund code runs
		if got := book.decline("evt-1", early); got != "outcome_unknown" {
			t.Errorf("%s: told %q", early, got)
		}
	}
	for _, status := range []int{401, 403, 500} { // the key is refused by Stripe
		api.getErr = status
		if _, reason := refundSale(api, kv, linkStore{blobs: blobs}, p); reason != "outcome_unknown" {
			t.Errorf("list %d: %q", status, reason)
		}
	}
	api.getErr = 0
	broken := p
	broken.Amount++
	if _, reason := refundSale(api, kv, linkStore{blobs: blobs}, broken); reason != "outcome_unknown" {
		t.Errorf("a plan that does not add up: %q", reason)
	}
	if _, reason := refundSale(api, kv, linkStore{blobs: blobs}, p); reason != "" || api.refunded["pi_A"]+api.refunded["pi_B"] != p.Amount {
		t.Errorf("at last: %q, %v", reason, api.refunded)
	}
}

// ---- the codes the till knows ----

// ut-docs payment-provider-contract.md "Refund: which answers are a refusal".
func TestRefundDeclineCodesAreTheOnesTheTillKnows(t *testing.T) {
	stripe := func(status int, body string) string {
		api := newLedger(map[string]int64{"pi_A": 1250})
		_, reason := refundSale(answerAPI{api, status, body}, memKV{}, linkStore{blobs: newFakeBlobs()}, partialRefund("evt-1"))
		return newBook().decline("evt-1", reason)
	}
	for _, c := range []struct {
		status int
		body   string
		want   string
	}{
		{400, `{"error":{"type":"invalid_request_error","code":"charge_disputed"}}`, "refund_denied"},
		{400, `{"error":{"type":"invalid_request_error","code":"charge_already_refunded"}}`, "refund_denied"},
		{400, `{"error":{"type":"invalid_request_error"}}`, "refund_denied"},
		{402, `{"error":{"type":"card_error","code":"some_new_code"}}`, "refund_denied"},
		{403, `{"error":{"type":"invalid_request_error"}}`, "refund_denied"},
		{200, `{"id":"re_1","status":"failed"}`, "refund_denied"},
		{200, `{"id":"re_1","status":"canceled"}`, "refund_denied"},
		{401, `{"error":{"type":"invalid_request_error"}}`, "invalid_secret_key"},
		{400, `<html>proxy</html>`, "outcome_unknown"},
		{302, ``, "outcome_unknown"},
		{500, `{"error":{"type":"api_error"}}`, "outcome_unknown"},
		{503, `{"error":{"type":"api_error","code":"charge_disputed"}}`, "outcome_unknown"},
		{400, `{"error":{"type":"idempotency_error"}}`, "outcome_unknown"},
	} {
		if got := stripe(c.status, c.body); got != c.want {
			t.Errorf("Stripe %d %s: %q, want %q", c.status, c.body, got, c.want)
		}
	}
	for code, want := range map[string]string{
		"refund_exceeds": "refund_denied", "not_refundable": "refund_denied", "refund_refused": "refund_denied",
		"refund_limit_exceeded": "refund_not_sent", "not_onboarded": "refund_not_sent", "no_dispatch": "refund_not_sent", "payment_not_found": "refund_not_sent",
		"provider_unavailable": "outcome_unknown", "http_502": "outcome_unknown", "offline": "outcome_unknown", "some_new_code": "outcome_unknown",
	} {
		b, _ := newBroker()
		b.refundAns = []string{`{"error":{"code":"` + code + `"}}`}
		if _, got := tapRefund(b, newBook(), partialRefund("evt-1")); got != want {
			t.Errorf("broker %s: %q, want %q", code, got, want)
		}
	}
	// Nothing outside the list leaves the plugin: till v0.45.0 would
	// unlock the sale on it.
	for in, want := range map[string]string{"refund_failed": "outcome_unknown", "network_error": "outcome_unknown", "": "outcome_unknown",
		"no_secret_key": "no_secret_key", "unknown_original_payment": "unknown_original_payment", "refund_partial": "refund_partial"} {
		if got := newBook().decline("evt-1", in); got != want {
			t.Errorf("%q leaves as %q, want %q", in, got, want)
		}
	}
}

// answerAPI gives one answer to every refund request.
type answerAPI struct {
	stripeAPI
	status int
	body   string
}

func (a answerAPI) call(m, p, f, k string) ([]byte, int, bool) {
	if m == "POST" {
		return []byte(a.body), a.status, true
	}
	return a.stripeAPI.call(m, p, f, k)
}

// An older open refund that never was made is forgotten later, not at once: it
// may still be on its way.
func TestAnOpenRefundThatWasNeverMadeIsForgottenLater(t *testing.T) {
	for _, broker := range []bool{false, true} {
		at(t, 1_800_000_000)
		id := "evt-1"
		blobs := newFakeBlobs()
		book := refundBook{kv: memKV{}, blobs: blobs}
		api := newLedger(map[string]int64{"pi_A": 1250})
		b := &cloudBroker{made: map[string]bool{}, script: []string{"offline"}, key: func() string { return id }}
		api.script = []string{"drop"}
		ask := func() string {
			if broker {
				_, reason := tapRefund(b, book, partialRefund(id))
				return reason
			}
			_, reason := refundSale(api, book.kv, linkStore{blobs: blobs}, partialRefund(id))
			return reason
		}
		ask()
		at(t, 1_800_000_000+5*60)
		id = "evt-2"
		if reason := ask(); reason != "" {
			t.Fatal(reason)
		}
		if open, _ := book.isOpen("evt-1"); !open {
			t.Errorf("broker %v: forgotten after 5 minutes", broker)
		}
		at(t, 1_800_000_000+20*60)
		id = "evt-3"
		if reason := ask(); reason != "" {
			t.Fatal(reason)
		}
		if open, _ := book.isOpen("evt-1"); open != broker { // the broker's one is only marked
			t.Errorf("broker %v: open %v after 20 minutes", broker, open)
		}
	}
}

func TestARetryWithARefusedKeyStaysUnknown(t *testing.T) {
	api, kv, links := newLedger(map[string]int64{"pi_A": 1250}), memKV{}, linkStore{blobs: newFakeBlobs()}
	api.script = []string{"lost"}
	refundSale(api, kv, links, partialRefund("evt-1"))
	for _, status := range []int{401, 403} {
		api.getErr = status
		if _, reason := refundSale(api, kv, links, partialRefund("evt-1")); reason != "outcome_unknown" {
			t.Errorf("%d: %q", status, reason)
		}
	}
}

// Stripe made the open refund, and it failed later: that money came back to
// the shop, so the new one is paid.
func TestAnOpenRefundThatFailedIsNotTheNewOne(t *testing.T) {
	api, kv, links := newLedger(map[string]int64{"pi_A": 1250}), memKV{}, linkStore{blobs: newFakeBlobs()}
	api.script = []string{"lost"}
	refundSale(api, kv, links, partialRefund("evt-1"))
	api.made[0]["status"] = "failed"
	if _, reason := refundSale(api, kv, links, partialRefund("evt-2")); reason != "" || len(api.made) != 2 {
		t.Fatalf("%q, %d refunds", reason, len(api.made))
	}
}

func TestABrokerRefundIsOnlyTakenForTheSameOne(t *testing.T) {
	id := "evt-1"
	b := &cloudBroker{made: map[string]bool{}, script: []string{"offline"}, key: func() string { return id }}
	book := newBook()
	ask := func(next string, amount int64) {
		t.Helper()
		id = next
		p := partialRefund(id)
		p.Amount = amount
		if _, reason := tapRefund(b, book, p); reason != "" && id != "evt-1" && id != "evt-4" {
			t.Fatalf("%s: %q", id, reason)
		}
	}
	ask("evt-1", 300) // never made
	ask("evt-2", 300)
	ask("evt-3", 300) // evt-2's money is not evt-1's
	if b.paid != 600 {
		t.Fatalf("paid %d of 600", b.paid)
	}
	b.script = []string{"offline, done"}
	ask("evt-4", 300)
	ask("evt-5", 200) // another amount
	if b.paid != 1100 {
		t.Fatalf("paid %d of 1100", b.paid)
	}
}

// Without an id there is no mark either: an unmarked refund is not this one.
func TestARefundWithoutAnIDDoesNotTakeAnUnmarkedOne(t *testing.T) {
	api := newLedger(map[string]int64{"pi_A": 1250})
	api.oldRefund("pi_A", 500, nowFn().Unix())
	if _, reason := refundSale(api, memKV{}, linkStore{blobs: newFakeBlobs()}, partialRefund("")); reason != "" || api.posts != 1 {
		t.Fatalf("%q, %d requests", reason, api.posts)
	}
}

// The older refund was counted as this one, and the till was stopped before it
// heard so: the retry answers the same and sends nothing.
func TestARetryAfterTakingTheOpenBrokerRefundSendsNothing(t *testing.T) {
	id := "evt-1"
	b := &cloudBroker{made: map[string]bool{}, script: []string{"offline, done"}, key: func() string { return id }}
	blobs := newFakeBlobs()
	book := refundBook{kv: memKV{}, blobs: blobs}
	tapRefund(b, book, partialRefund(id))
	id = "evt-2"
	for range 2 {
		if _, reason := tapRefund(b, book, partialRefund(id)); reason != "" || b.paid != 500 {
			t.Fatalf("%q, paid %d", reason, b.paid)
		}
		book.write(openRefund{ID: id, Broker: true, Sent: true, PIs: []string{"pi_A"}}) // killed before it was closed
	}
}

// An older broker refund is open and the total cannot be read: nobody can say
// whether it was made, so nothing is sent.
func TestABrokerRefundWaitsWhileTheOpenOneCannotBeSettled(t *testing.T) {
	id := "evt-1"
	b := &cloudBroker{made: map[string]bool{}, script: []string{"offline, done"}, key: func() string { return id }}
	book := newBook()
	tapRefund(b, book, partialRefund(id))
	b.noStatus = true
	id = "evt-2"
	if _, reason := tapRefund(b, book, partialRefund(id)); reason != "refund_not_sent" || b.paid != 500 {
		t.Errorf("first try: %q, paid %d", reason, b.paid)
	}
	// The first try was killed after it was written down, before it settled.
	id = "evt-3"
	book.begin(openRefund{ID: id, Broker: true, PIs: []string{"pi_A"}})
	if _, reason := tapRefund(b, book, partialRefund(id)); reason != "refund_not_sent" || b.paid != 500 {
		t.Errorf("killed first try: %q, paid %d", reason, b.paid)
	}
	b.noStatus = false
	book.begin(openRefund{ID: id, Broker: true, PIs: []string{"pi_A"}})
	if _, reason := tapRefund(b, book, partialRefund(id)); reason != "" || b.paid != 500 {
		t.Errorf("total readable again: %q, paid %d", reason, b.paid)
	}
}

// The total cannot be read at the first refund. Sent anyway and without an
// answer, nothing could tell later whether it was made, and a new id would pay
// it again (1000 for 500).
func TestABrokerRefundIsNotSentWithoutTheTotal(t *testing.T) {
	id := "evt-1"
	b := &cloudBroker{made: map[string]bool{}, script: []string{"offline, done"}, noStatus: true, key: func() string { return id }}
	book := newBook()
	if _, reason := tapRefund(b, book, partialRefund(id)); reason != "refund_not_sent" || b.paid != 0 {
		t.Errorf("total not readable: %q, paid %d", reason, b.paid)
	}
	b.noStatus = false
	id = "evt-2"
	if _, reason := tapRefund(b, book, partialRefund(id)); reason != "outcome_unknown" || b.paid != 500 {
		t.Errorf("readable, answer lost: %q, paid %d", reason, b.paid)
	}
	id = "evt-3"
	if _, reason := tapRefund(b, book, partialRefund(id)); reason != "" || b.paid != 500 {
		t.Errorf("new id: %q, paid %d", reason, b.paid)
	}
}

// Once sent, a retry goes to the cloud, which finds the refund by its key.
func TestABrokerRetryAfterSendingDoesNotNeedTheTotal(t *testing.T) {
	b := &cloudBroker{made: map[string]bool{}, script: []string{"offline, done"}, key: func() string { return "evt-1" }}
	book := newBook()
	tapRefund(b, book, partialRefund("evt-1"))
	b.noStatus = true
	b.script = []string{"not_onboarded"}
	if _, reason := tapRefund(b, book, partialRefund("evt-1")); reason != "outcome_unknown" {
		t.Errorf("refused on the retry: %q", reason)
	}
	if _, reason := tapRefund(b, book, partialRefund("evt-1")); reason != "" || b.paid != 500 {
		t.Errorf("%q, paid %d", reason, b.paid)
	}
}

// One damaged record is an open refund on an unknown payment: other refunds go
// on, and a refund it stands for is still recognised by its mark.
func TestADamagedRecordDoesNotBlockTheShop(t *testing.T) {
	kv, blobs := memKV{}, newFakeBlobs()
	links := linkStore{blobs: blobs}
	api := newLedger(map[string]int64{"pi_A": 1250, "pi_B": 1250})
	api.script = []string{"lost"}
	refundSale(api, kv, links, partialRefund("evt-1"))
	blobs.m[openBlobName("evt-1")] = []byte("{broken")
	b := partialRefund("evt-2")
	b.OriginalPayments = []origPayment{{TransactionRef: "pi_B", Amount: 1250}}
	if _, reason := refundSale(api, kv, links, b); reason != "" || api.refunded["pi_B"] != 500 {
		t.Errorf("another payment: %q, paid %d", reason, api.refunded["pi_B"])
	}
	for range 2 {
		if _, reason := refundSale(api, kv, links, partialRefund("evt-3")); reason != "" || api.refunded["pi_A"] != 500 {
			t.Errorf("the same payment: %q, paid %d", reason, api.refunded["pi_A"])
		}
	}
	if _, reason := refundSale(api, kv, links, partialRefund("evt-4")); reason != "" || api.refunded["pi_A"] != 1000 {
		t.Errorf("a real second refund: %q, paid %d", reason, api.refunded["pi_A"])
	}
	id := "evt-5"
	blobs.m[openBlobName("evt-x")] = []byte("{broken")
	c := &cloudBroker{made: map[string]bool{}, key: func() string { return id }}
	if _, reason := tapRefund(c, refundBook{kv: kv, blobs: blobs}, partialRefund(id)); reason != "" || c.paid != 500 {
		t.Errorf("broker: %q, paid %d", reason, c.paid)
	}
}

// v1.14.1's list is damaged: any id may be in it, so each is looked up first.
func TestADamagedOldListDoesNotBlockTheShop(t *testing.T) {
	kv, blobs := memKV{}, newFakeBlobs()
	links, book := linkStore{blobs: blobs}, refundBook{kv: kv, blobs: blobs}
	api := newLedger(map[string]int64{"pi_A": 1250})
	api.script = []string{"lost"}
	refundSale(api, kv, links, partialRefund("evt-1"))
	clear(blobs.m)
	kv["refunds_open"] = "{broken"
	if got := book.decline("evt-1", "no_secret_key"); got != "outcome_unknown" {
		t.Errorf("before the lookup: %q", got)
	}
	if _, reason := refundSale(api, kv, links, partialRefund("evt-1")); reason != "" || api.refunded["pi_A"] != 500 {
		t.Errorf("the open one: %q, paid %d", reason, api.refunded["pi_A"])
	}
	if _, reason := refundSale(api, kv, links, partialRefund("evt-2")); reason != "" || api.refunded["pi_A"] != 1000 {
		t.Errorf("another one: %q, paid %d", reason, api.refunded["pi_A"])
	}
	api.refunded["pi_A"] = 1250
	_, reason := refundSale(api, kv, links, partialRefund("evt-3"))
	if got := book.decline("evt-3", reason); got != "refund_denied" {
		t.Errorf("a refusal: %q, told %q", reason, got)
	}
}

// The clock was a year ahead at the first refund and was set right later: the
// days after the update end all the same.
func TestAClockFarAheadAtTheFirstRefund(t *testing.T) {
	const now = 1_800_000_000
	api := newLedger(map[string]int64{"pi_A": 1250, "pi_B": 1250})
	kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
	b := partialRefund("evt-1")
	b.OriginalPayments = []origPayment{{TransactionRef: "pi_B", Amount: 1250}}
	at(t, now+365*day)
	refundSale(api, kv, links, b)
	at(t, now)
	b.EventID = "evt-2"
	refundSale(api, kv, links, b)
	api.oldRefund("pi_A", 500, now+9*day)
	at(t, now+10*day)
	if _, reason := refundSale(api, kv, links, partialRefund("evt-3")); reason != "" {
		t.Fatalf("held up by a Dashboard refund: %q", reason)
	}
}

// Stripe's list says nothing about a broker refund, nor the total about a
// direct one: neither settles the other's record.
func TestBrokerAndDirectRecordsAreKeptApart(t *testing.T) {
	kv, blobs := memKV{}, newFakeBlobs()
	book := refundBook{kv: kv, blobs: blobs}
	at(t, 1_800_000_000)
	zero := int64(0)
	book.write(openRefund{ID: "evt-b", At: nowFn().Unix(), Broker: true, Sent: true, Amount: 500, Before: &zero, PIs: []string{"pi_A"}})
	book.write(openRefund{ID: "evt-d", At: nowFn().Unix(), Amount: 500, Before: &zero, PIs: []string{"pi_A"}})
	at(t, 1_800_000_000+3600)
	for _, c := range []struct {
		broker bool
		want   string
	}{{true, "evt-b"}, {false, "evt-d"}} {
		got, err := book.others(openRefund{ID: "evt-n", Broker: c.broker, PIs: []string{"pi_A"}})
		if err != nil || len(got) != 1 || got[0].ID != c.want {
			t.Errorf("broker %v: %+v %v", c.broker, got, err)
		}
	}
	refundSale(newLedger(map[string]int64{"pi_A": 1250}), kv, linkStore{blobs: blobs}, partialRefund("evt-1"))
	if open, _ := book.isOpen("evt-b"); !open {
		t.Error("a direct refund closed the broker's record")
	}
}

func TestARetryWithItsOwnRecordDamagedIsLookedUp(t *testing.T) {
	api, kv, blobs := newLedger(map[string]int64{"pi_A": 1250}), memKV{}, newFakeBlobs()
	links := linkStore{blobs: blobs}
	api.script = []string{"lost"}
	refundSale(api, kv, links, partialRefund("evt-1"))
	blobs.m[openBlobName("evt-1")] = []byte("{broken")
	if _, reason := refundSale(api, kv, links, partialRefund("evt-1")); reason != "" || api.refunded["pi_A"] != 500 {
		t.Fatalf("%q, paid %d", reason, api.refunded["pi_A"])
	}
}

// v1.14.1's list holds only ids: the payment and the path come from the retry.
func TestAnIDFromTheOldListGetsItsPayment(t *testing.T) {
	book := refundBook{kv: memKV{"refunds_open": `["evt-1"]`}, blobs: newFakeBlobs()}
	try, reason := book.begin(openRefund{ID: "evt-1", Broker: true, PIs: []string{"pi_A"}})
	if reason != "" || !try.earlier || !try.rec.Sent || !try.rec.Broker || len(try.rec.PIs) != 1 {
		t.Fatalf("%q %+v", reason, try.rec)
	}
}

// Killed before it was sent, then refused by the cloud: nothing was ever sent.
func TestABrokerRefusalAfterAKilledFirstTryIsARefusal(t *testing.T) {
	b := &cloudBroker{made: map[string]bool{}, script: []string{"not_onboarded"}, key: func() string { return "evt-1" }}
	book := newBook()
	book.begin(openRefund{ID: "evt-1", Broker: true, PIs: []string{"pi_A"}})
	if _, reason := tapRefund(b, book, partialRefund("evt-1")); reason != "refund_not_sent" || b.paid != 0 {
		t.Fatalf("%q, paid %d", reason, b.paid)
	}
}
