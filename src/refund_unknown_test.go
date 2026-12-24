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
		`{"id":"re_1","status":"failed"}`:        "refund_failed",
		`{"error":{"code":"charge_disputed"}}`:   "charge_disputed",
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
	book.begin("evt-1")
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
	key    func() string
	script []string
	made   map[string]bool
	paid   int64
}

func (b *cloudBroker) providerCall(_, _ string, body []byte) ([]byte, int32) {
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
		`{"refund_id":"re_1","status":"failed"}`:          "refund_failed",
		`{"refund_id":"re_1","status":"canceled"}`:        "refund_failed",
		`{"refund_id":"re_1","status":"requires_action"}`: "outcome_unknown",
		`{"refund_id":"re_1","status":"pending"}`:         "",
		`{"status":"succeeded"}`:                          "outcome_unknown",
		`{"error":{"code":"idempotency_mismatch"}}`:       "outcome_unknown", // a refund under this key exists
		`{"error":{"code":"some_new_code"}}`:              "outcome_unknown",
		`{"error":{"code":"refund_exceeds"}}`:             "refund_exceeds",
		`{"error":{"code":"not_onboarded"}}`:              "not_onboarded",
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
		if _, reason := refundSale(api, memKV{}, links, partialRefund("evt-1")); reason != "refund_not_recorded" || api.posts != 0 || mayHaveMoved(reason) {
			t.Errorf("%s: %q, %d requests", name, reason, api.posts)
		}
		b, _ := newBroker()
		b.refundAns = []string{`{"refund_id":"re_1"}`}
		if _, reason := tapRefund(b, refundBook{kv: memKV{}, blobs: links.blobs}, partialRefund("evt-1")); reason != "refund_not_recorded" || len(b.calls) != 0 {
			t.Errorf("%s, broker: %q, %v", name, reason, b.calls)
		}
	}
}

// The record cannot be read, so nobody knows whether an earlier try is open.
// Nothing is sent, and the sale is not unlocked.
func TestUnreadableRecordIsUnknownAndSendsNothing(t *testing.T) {
	for name, set := range map[string]func(kv memKV, b *fakeBlobs){
		"blob store":              func(_ memKV, b *fakeBlobs) { b.deny = true },
		"the list from v1.14.1":   func(kv memKV, _ *fakeBlobs) { kv["refunds_open"] = "{broken" },
		"open, then not readable": func(kv memKV, b *fakeBlobs) { refundBook{kv: kv, blobs: b}.begin("evt-1"); b.deny = true },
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
		if _, reason := book.begin(fmt.Sprintf("evt-%d", i)); reason != "" {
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

// The record could not be deleted after a clear refusal: unknown is the safe
// word, and the next try asks Stripe.
func TestRecordThatStaysKeepsTheRefundOpen(t *testing.T) {
	api, kv, blobs := newLedger(map[string]int64{"pi_A": 100}), memKV{}, newFakeBlobs()
	blobs.denyDel = true
	book := refundBook{kv: kv, blobs: blobs}
	_, reason := refundSale(api, kv, linkStore{blobs: blobs}, partialRefund("evt-1"))
	if got := book.decline("evt-1", reason); reason != "amount_too_large" || got != "outcome_unknown" {
		t.Fatalf("%q, told %q", reason, got)
	}
}

func TestOpenRefundWithoutAReferenceStaysUnknown(t *testing.T) {
	p := eventPayload{Amount: 500, OriginalSaleID: "sale-1", EventID: "evt-1"}
	kv, blobs := memKV{}, newFakeBlobs()
	api := newLedger(nil)
	if _, reason := refundSale(api, kv, linkStore{blobs: blobs}, p); reason != "unknown_original_payment" {
		t.Fatalf("first try: %q", reason)
	}
	refundBook{kv: kv, blobs: blobs}.begin("evt-1")
	if _, reason := refundSale(api, kv, linkStore{blobs: blobs}, p); reason != "outcome_unknown" {
		t.Fatalf("retry: %q", reason)
	}
}

func TestBrokerHostRefusals(t *testing.T) {
	for _, c := range []struct {
		rc      int32
		earlier bool
		want    string
	}{{-2, false, "refund_denied"}, {-2, true, "outcome_unknown"}, {-3, false, "outcome_unknown"}, {-3, true, "outcome_unknown"}} {
		b, _ := newBroker()
		b.refundRC = c.rc
		book := newBook()
		if c.earlier {
			book.begin("evt-1")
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
		"before the upgrade, recent":              {upgraded - 5*day, upgraded + 3600, true},
		"clock differs a little":                  {upgraded + 3600, upgraded + 7200, true},
		"a month before":                          {upgraded - 31*day, upgraded + 3600, false},
		"after the upgrade":                       {upgraded + 3*day, upgraded + 4*day, false},
		"before the upgrade, tried a month later": {upgraded - 5*day, upgraded + 40*day, false},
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

// The extra question before a first refund ends a month after the upgrade, and
// a wrong key is still a plain refusal.
func TestFirstRefundLooksUpOnlyNearTheUpgrade(t *testing.T) {
	api := newLedger(map[string]int64{"pi_A": 1250})
	kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
	at(t, 1_800_000_000)
	refundSale(api, kv, links, partialRefund("evt-1"))
	if api.gets != 1 {
		t.Fatalf("%d lookups on the day", api.gets)
	}
	at(t, 1_800_000_000+32*day)
	refundSale(api, kv, links, partialRefund("evt-2"))
	if api.gets != 1 || api.refunded["pi_A"] != 1000 {
		t.Fatalf("%d lookups after a month", api.gets)
	}
	for status, want := range map[int]string{401: "invalid_secret_key", 403: "key_lacks_permission", 500: "outcome_unknown", -1: "outcome_unknown"} {
		api := newLedger(map[string]int64{"pi_A": 1250})
		api.getErr = status
		if _, reason := refundSale(api, memKV{}, linkStore{blobs: newFakeBlobs()}, partialRefund("evt-1")); reason != want || api.posts != 0 {
			t.Errorf("list answers %d: %q, %d requests", status, reason, api.posts)
		}
	}
}
