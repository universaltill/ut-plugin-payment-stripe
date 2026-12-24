package main

// Refunds whose result is not known. The till unlocks a sale on every decline
// code but refund_outcome_unknown, outcome_unknown and refund_partial, and the
// next try then has a new id, which is a second refund. So:
//   - a lost answer, a 5xx, a 409, a 429 or an unreadable answer is
//     outcome_unknown;
//   - the refund's id is written down BEFORE anything is sent and stays there
//     until the result is certain;
//   - while it stands, the next try of that id first reads Stripe's list of
//     refunds and sends nothing when that cannot be read
//     (docs.stripe.com/error-low-level: "Retrieve the relevant object"), and no
//     refusal from elsewhere (key revoked, till not connected) closes it.

import (
	"encoding/json"
	"net/url"
	"slices"
)

const (
	openRefundsKey = "refunds_open" // one bounded key: a list of refund ids
	maxOpenRefunds = 64
)

func loadOpenRefunds(kv kvStore) []string {
	var ids []string
	_ = json.Unmarshal([]byte(kv.get(openRefundsKey)), &ids)
	return ids
}

func refundIsOpen(kv kvStore, id string) bool {
	return id != "" && slices.Contains(loadOpenRefunds(kv), id)
}

// setRefundOpen adds or removes id. A write that fails does not stop a refund:
// the same id still has the same Idempotency-Key at Stripe.
func setRefundOpen(kv kvStore, id string, open bool) {
	ids := loadOpenRefunds(kv)
	if id == "" || slices.Contains(ids, id) == open {
		return
	}
	if open {
		ids = append(ids, id)
		ids = ids[max(0, len(ids)-maxOpenRefunds):]
	} else {
		ids = slices.DeleteFunc(ids, func(s string) bool { return s == id })
	}
	b, _ := json.Marshal(ids)
	if err := kv.put(openRefundsKey, b); err != nil {
		logf("stripe: could not save the open refunds (%v)", err)
	}
}

// guardRefund runs one refund. earlier: a try of the same id may have moved the
// money already; run must then prove any other answer than outcome_unknown.
func guardRefund(kv kvStore, id string, run func(earlier bool) (refID, decline string)) (string, string) {
	earlier := refundIsOpen(kv, id)
	setRefundOpen(kv, id, true)
	ref, reason := run(earlier)
	if reason != errOutcomeUnknown && reason != declineRefundPartial {
		setRefundOpen(kv, id, false)
	}
	return ref, reason
}

// refundDecline words a decline of refund id: a refusal from outside
// guardRefund does not close a refund that may have been made.
func refundDecline(kv kvStore, id, reason string) string {
	if reason != declineRefundPartial && refundIsOpen(kv, id) {
		return errOutcomeUnknown
	}
	return reason
}

// refundRow is a refund as Stripe returns it (docs.stripe.com/api/refunds/object).
type refundRow struct {
	ID       string            `json:"id"`
	Status   string            `json:"status"`
	Amount   int64             `json:"amount"`
	Metadata map[string]string `json:"metadata"`
}

// refundMetaKey carries our Idempotency-Key on the refund, so it can still be
// found after Stripe forgot the key (24 hours or more).
const refundMetaKey = "ut_refund_key"

// refundVerdict words a refund's status: "" = the money is on its way back.
func refundVerdict(status string) string {
	switch status {
	case "succeeded", "pending":
		return ""
	case "failed", "canceled":
		return "refund_failed"
	}
	return errOutcomeUnknown // requires_action or a new status: made, not finished
}

// findRefund looks for an earlier refund made under idem. reason is
// outcome_unknown when Stripe's list cannot settle it: not readable, or a
// refund of the same amount without our mark (made by an older version).
func findRefund(api stripeAPI, pi string, amount int64, idem string) (row refundRow, found bool, reason string) {
	body, status, ok := api.call("GET", "/v1/refunds?limit=100&payment_intent="+url.QueryEscape(pi), "", "")
	var list struct {
		Data *[]refundRow `json:"data"`
	}
	if !ok || status != 200 || json.Unmarshal(body, &list) != nil || list.Data == nil {
		return refundRow{}, false, errOutcomeUnknown
	}
	for _, r := range *list.Data {
		if r.Metadata[refundMetaKey] == idem {
			return r, true, ""
		}
	}
	for _, r := range *list.Data {
		if r.Metadata[refundMetaKey] == "" && r.Amount == amount {
			return refundRow{}, false, errOutcomeUnknown
		}
	}
	return refundRow{}, false, ""
}
