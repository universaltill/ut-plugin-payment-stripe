package main

import (
	"encoding/json"
	"net/url"
	"strconv"
	"testing"
)

// ledgerStripe behaves like Stripe's documented /v1/refunds: an amount above
// the unrefunded remainder is refused, and a request repeating an
// Idempotency-Key returns the first answer without refunding again.
// loseReplies makes the next N calls succeed AT STRIPE while the plugin sees
// a transport failure (reply lost).
type ledgerStripe struct {
	captured    map[string]int64
	refunded    map[string]int64
	byKey       map[string][]byte
	idemKeys    []string
	loseReplies int
	// script: what happens to the next POSTs, one word each: "lost" (done, no
	// answer), "drop" (not done, no answer), "500done", "500" (both stored
	// under the key), "409", "429", "401" (not done, not stored), "ok".
	script []string
	status map[string]int // stored HTTP status per key
	made   []map[string]any
	gets   int
	getErr int // HTTP status of GET /v1/refunds (0 = works, -1 = no answer)
	posts  int
	n      int
}

func newLedger(captured map[string]int64) *ledgerStripe {
	return &ledgerStripe{captured: captured, refunded: map[string]int64{}, byKey: map[string][]byte{}, status: map[string]int{}}
}

func (l *ledgerStripe) call(method, path, form, idemKey string) ([]byte, int, bool) {
	if method == "GET" { // docs.stripe.com/api/refunds/list
		l.gets++
		if l.getErr < 0 {
			return nil, 0, false
		}
		if l.getErr > 0 {
			return []byte(`{"error":{"type":"api_error"}}`), l.getErr, true
		}
		u, _ := url.Parse(path)
		rows := []any{}
		for _, r := range l.made {
			if r["payment_intent"] == u.Query().Get("payment_intent") {
				rows = append(rows, r)
			}
		}
		b, _ := json.Marshal(map[string]any{"object": "list", "data": rows})
		return b, 200, true
	}
	l.posts++
	step := "ok"
	if len(l.script) > 0 {
		step, l.script = l.script[0], l.script[1:]
	}
	switch step {
	case "drop":
		return nil, 0, false
	case "401":
		return []byte(invalidKeyBody), 401, true
	case "409":
		return []byte(`{"error":{"type":"idempotency_error","code":"idempotency_key_in_use"}}`), 409, true
	case "429":
		return []byte(`{"error":{"code":"lock_timeout"}}`), 429, true
	}
	l.idemKeys = append(l.idemKeys, idemKey)
	q, _ := url.ParseQuery(form)
	pi := q.Get("payment_intent")
	amt, _ := strconv.ParseInt(q.Get("amount"), 10, 64)
	var body []byte
	status := 200
	if prev, ok := l.byKey[idemKey]; ok && idemKey != "" {
		body, status = prev, l.status[idemKey]
	} else if step == "500" {
		body, status = []byte(`{"error":{"type":"api_error"}}`), 500
		l.byKey[idemKey], l.status[idemKey] = body, status
	} else {
		left := l.captured[pi] - l.refunded[pi]
		switch {
		case left == 0:
			body, status = []byte(`{"error":{"code":"charge_already_refunded"}}`), 400
		case amt > left:
			body, status = []byte(`{"error":{"code":"amount_too_large"}}`), 400
		default:
			l.refunded[pi] += amt
			l.n++
			row := map[string]any{"id": "re_" + strconv.Itoa(l.n), "status": "succeeded", "amount": amt, "payment_intent": pi, "created": nowFn().Unix(),
				"metadata": map[string]string{"ut_refund_key": q.Get("metadata[ut_refund_key]")}}
			l.made = append(l.made, row)
			body, _ = json.Marshal(row)
			if step == "500done" {
				body, status = []byte(`{"error":{"type":"api_error"}}`), 500
			}
		}
		if idemKey != "" {
			l.byKey[idemKey], l.status[idemKey] = body, status
		}
	}
	if step == "lost" {
		return nil, 0, false
	}
	if l.loseReplies > 0 {
		l.loseReplies--
		return nil, 0, false
	}
	return body, status, true
}

// oldRefund puts a refund on pi that carries no mark of ours: made in the
// Dashboard, or by a version before v1.14.1.
func (l *ledgerStripe) oldRefund(pi string, amount, created int64) {
	l.n++
	l.refunded[pi] += amount
	l.made = append(l.made, map[string]any{"id": "re_old" + strconv.Itoa(l.n), "status": "succeeded", "amount": amount,
		"payment_intent": pi, "created": created, "metadata": map[string]string{}})
}

func newBook() refundBook { return refundBook{kv: memKV{}, blobs: newFakeBlobs()} }

func refundEvent(amount int64, legs ...origPayment) eventPayload {
	return eventPayload{Amount: amount, OriginalSaleID: "sale-1", OriginalPayments: legs}
}

func TestRefundSendsIdempotencyKeyFromEventAndPaymentIntent(t *testing.T) {
	api := newLedger(map[string]int64{"pi_sale": 1250})
	p := refundEvent(500, origPayment{TransactionRef: "pi_sale", Amount: 1250})
	p.EventID = "evt-42"
	if _, reason := refundSale(api, memKV{}, linkStore{blobs: newFakeBlobs()}, p); reason != "" {
		t.Fatal(reason)
	}
	if len(api.idemKeys) != 1 || api.idemKeys[0] != "ut-refund-evt-42-pi_sale" {
		t.Fatalf("idempotency keys: %q", api.idemKeys)
	}
}

func TestPartialRefundLostReplyIsNotRefundedTwice(t *testing.T) {
	api := newLedger(map[string]int64{"pi_sale": 1250})
	api.loseReplies = 1
	p := refundEvent(500, origPayment{TransactionRef: "pi_sale", Amount: 1250})
	p.EventID = "evt-1"
	kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
	_, r1 := refundSale(api, kv, links, p)
	id, r2 := refundSale(api, kv, links, p)
	if r1 != "outcome_unknown" || r2 != "" || id == "" {
		t.Fatalf("got %q / %q / %q", r1, r2, id)
	}
	if api.refunded["pi_sale"] != 500 {
		t.Fatalf("refunded %d, want 500 (no double refund)", api.refunded["pi_sale"])
	}
}

func TestFullRefundLostReplyRetryIsRecordable(t *testing.T) {
	api := newLedger(map[string]int64{"pi_sale": 1250})
	api.loseReplies = 1
	p := refundEvent(1250, origPayment{TransactionRef: "pi_sale", Amount: 1250})
	p.EventID = "evt-1"
	kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
	refundSale(api, kv, links, p)
	id, reason := refundSale(api, kv, links, p)
	if reason != "" || id == "" {
		t.Fatalf("retry should approve with the original refund, got %q / %q", id, reason)
	}
	if api.refunded["pi_sale"] != 1250 {
		t.Fatalf("refunded %d", api.refunded["pi_sale"])
	}
}

func TestLostReplyRetryDoesNotMoveOnToTheOtherLeg(t *testing.T) {
	api := newLedger(map[string]int64{"pi_A": 2500, "pi_B": 2500})
	api.loseReplies = 1
	p := refundEvent(2500, origPayment{TransactionRef: "pi_A", Amount: 2500}, origPayment{TransactionRef: "pi_B", Amount: 2500})
	p.EventID = "evt-1"
	kv, links := memKV{}, linkStore{blobs: newFakeBlobs()}
	refundSale(api, kv, links, p)
	refundSale(api, kv, links, p)
	if got := api.refunded["pi_A"] + api.refunded["pi_B"]; got != 2500 {
		t.Fatalf("refunded %d in total for a 2500 refund", got)
	}
}
