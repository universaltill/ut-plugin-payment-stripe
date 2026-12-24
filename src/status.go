package main

// payment.stripe.status: what happened to a payment, a capture or a release
// whose answer the till did not get (ut-docs reference/payment-provider-contract.md
// section A). Read only: it never writes storage and only GETs at Stripe.
// "pending" is the answer to every doubt.
//
// A payment is found by the attempt record, else by core's own reference, else
// by Stripe's search for metadata ut_request_id. docs.stripe.com/search (read
// 2026-12-24): new data is searchable in under a minute as a rule, not at once;
// not offered in India. An empty search is "not_found": core may then send the
// same request again, and its Idempotency-Key gives the same PaymentIntent back.

import (
	"encoding/json"
	"net/url"
	"regexp"
	"time"
)

const (
	kindAuthorize = "authorize"
	kindCapture   = "capture"
	kindRelease   = "release"

	verdictApproved  = "approved"
	verdictDeclined  = "declined"
	verdictCancelled = "cancelled"
	verdictNotFound  = "not_found"
	verdictPending   = "pending"

	// The lost capture or release may still be under way: a hold "stands" only
	// when it still does after this wait. The till waits 10 s for the answer.
	secondLook = 3 * time.Second
)

// searchableID: what may stand inside the quotes of a search query.
var searchableID = regexp.MustCompile(`^[A-Za-z0-9:._-]{1,128}$`)

func verdict(outcome, reason string) map[string]any {
	m := map[string]any{"outcome": outcome}
	if reason != "" {
		m["error"] = reason
	}
	return m
}

func statusAnswer(api stripeAPI, kv kvStore, clk clock, p eventPayload, hostMode string, slip bool) []byte {
	m := verdict(verdictPending, "unsupported_kind")
	switch p.Kind {
	case kindAuthorize:
		m = authorizeVerdict(api, kv, p, slip)
	case kindCapture, kindRelease:
		m = holdVerdict(api, clk, p)
	}
	if reason, ok := m["error"].(string); ok {
		m["error"] = hostKeyReason(reason, hostMode)
	}
	b, _ := json.Marshal(m)
	return b
}

func authorizeVerdict(api stripeAPI, kv kvStore, p eventPayload, slip bool) map[string]any {
	id := p.AuthorizeRequestID
	if id == "" {
		return verdict(verdictPending, "invalid_request_id")
	}
	list, err := readAttempts(kv)
	if err != nil {
		logf("stripe: status: the attempt record cannot be read (%v)", err)
		return verdict(verdictPending, "record_unreadable")
	}
	for _, rec := range list {
		if rec.ID == id && rec.Ref != "" {
			return paymentVerdict(api, rec.Ref, "", p, slip)
		}
	}
	if validPIRef(p.TransactionRef) {
		return paymentVerdict(api, p.TransactionRef, id, p, slip)
	}
	refs, reason := searchPayments(api, id)
	if reason != "" {
		return verdict(verdictPending, reason)
	}
	// One request can have a cancelled try and a later one. Paid wins; one that
	// is not over keeps the whole request open. Two paid ones are two payments:
	// a manager must see that, so it is no clean approval.
	out, paid := verdict(verdictNotFound, ""), map[string]any(nil)
	for i, ref := range refs {
		m := paymentVerdict(api, ref, id, p, slip)
		switch {
		case m["outcome"] == verdictApproved && paid != nil:
			logf("stripe: status: two payments went through for one request")
			return verdict(verdictPending, "paid_twice")
		case m["outcome"] == verdictApproved:
			paid = m
		case i == 0 || m["outcome"] == verdictPending:
			out = m
		}
	}
	if paid != nil {
		return paid
	}
	return out
}

// paymentVerdict reads one PaymentIntent. requestID, when set, must be the one
// it was made for.
func paymentVerdict(api stripeAPI, ref, requestID string, p eventPayload, slip bool) map[string]any {
	i, reason := readPI(api, ref)
	switch {
	case reason != "":
		return verdict(verdictPending, reason)
	case requestID != "" && i.RequestID != requestID:
		return verdict(verdictPending, "other_payment")
	case i.Status == statusCanceled:
		return verdict(verdictCancelled, "")
	case i.Status != statusCaptured && i.Status != statusHeld:
		return verdict(verdictPending, "")
	case !sameCurrency(p.Currency, i.Currency):
		return verdict(verdictPending, "payment_mismatch")
	}
	out := outcome{approved: true, authCode: ref}
	if i.Status == statusHeld {
		if !i.Hold || i.Capturable != p.Amount { // manual capture that never came: no money yet
			return verdict(verdictPending, "not_captured")
		}
		out.held = true
		out.captureBefore, out.captureBeforeEstimated = holdEnds(i)
	} else if i.Received != p.Amount {
		if out.tip = tipFor(i.Received, p.Amount, i.Tip); out.tip == 0 {
			return verdict(verdictPending, "payment_mismatch")
		}
	}
	if slip {
		out.slip = cardSlip(i.Card)
	}
	m := approvedFields(p.Amount, i.Currency, out)
	m["transaction_ref"] = ref
	return m
}

// holdVerdict is the state of a capture or a release: "declined" means that the
// hold still stands. A hold that ended is no answer to a capture; the same
// capture sent again says hold_gone.
func holdVerdict(api stripeAPI, clk clock, p eventPayload) map[string]any {
	if !validPIRef(p.TransactionRef) {
		return verdict(verdictPending, "invalid_transaction_ref")
	}
	i, reason := readPI(api, p.TransactionRef)
	if reason == "" && i.Status == statusHeld {
		clk.sleep(secondLook)
		i, reason = readPI(api, p.TransactionRef)
	}
	switch {
	case reason != "":
		return verdict(verdictPending, reason)
	case i.Status == statusHeld:
		return verdict(verdictDeclined, "")
	case p.Kind == kindRelease && i.Status == statusCanceled,
		p.Kind == kindCapture && i.Status == statusCaptured && i.Received == p.Amount && sameCurrency(p.Currency, i.Currency):
		m := verdict(verdictApproved, "")
		m["amount"], m["transaction_ref"] = p.Amount, p.TransactionRef
		return m
	}
	return verdict(verdictPending, "")
}

// searchPayments lists the PaymentIntents made for one request id.
func searchPayments(api stripeAPI, id string) (refs []string, reason string) {
	if !searchableID.MatchString(id) {
		return nil, "invalid_request_id"
	}
	q := url.Values{"limit": {"10"}, "query": {`metadata["ut_request_id"]:"` + id + `"`}}
	body, status, ok := api.call("GET", "/v1/payment_intents/search?"+q.Encode(), "", "")
	if !ok {
		return nil, "network_error"
	}
	if status != 200 {
		return nil, apiReason(status, body)
	}
	var list struct {
		Data *[]struct {
			ID       string            `json:"id"`
			Metadata map[string]string `json:"metadata"`
		} `json:"data"`
		HasMore bool `json:"has_more"`
	}
	if json.Unmarshal(body, &list) != nil || list.Data == nil || list.HasMore {
		return nil, errStripe
	}
	for _, d := range *list.Data {
		if !validPIRef(d.ID) || d.Metadata["ut_request_id"] != id {
			return nil, errStripe
		}
		refs = append(refs, d.ID)
	}
	return refs, ""
}
