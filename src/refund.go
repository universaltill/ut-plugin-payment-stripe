package main

// Provider refund against the original PaymentIntent (ut-docs#6438). Untagged
// so the money path is covered by `go test`; main.go only wires the host.

import (
	"encoding/json"
	"fmt"
	"net/url"
)

const declineUnknownOriginal = "unknown_original_payment"

// stripeTooLarge are Stripe's definite "this charge cannot take that refund"
// answers; only these let a split-tender refund move on to the next leg.
func stripeTooLarge(code string) bool {
	return code == "charge_already_refunded" || code == "amount_too_large"
}

// refundOne asks Stripe to refund amount on one PaymentIntent. done=true on
// success (refID set). tooLarge=true when Stripe definitively says this
// charge cannot take it. Otherwise reason is the decline code; outcome_unknown
// when the money may have moved. idem is the Idempotency-Key ("" = none): the
// till re-sends the same event id when the cashier retries a refund whose reply
// was lost, and Stripe then replays the first answer instead of refunding again
// (ut-docs#6598). When t says an earlier try may have gone through, Stripe's
// list is read before anything is sent (refundopen.go).
func refundOne(api stripeAPI, pi string, amount int64, idem string, t refundTry) (refID string, done, tooLarge bool, reason string) {
	if t.mustLook() || t.blocked || len(t.others) > 0 {
		r, found, reason := findRefund(api, pi, amount, idem, t)
		if found {
			reason = refundVerdict(r.Status)
			return r.ID, reason == "", false, reason
		}
		if reason != "" {
			return "", false, false, reason
		}
	}
	form := fmt.Sprintf("payment_intent=%s&amount=%d", url.QueryEscape(pi), amount)
	if idem != "" {
		form += "&metadata[" + refundMetaKey + "]=" + url.QueryEscape(idem)
	}
	body, status, ok := api.call("POST", "/v1/refunds", form, idem)
	if indeterminate(status, ok) {
		return "", false, false, errOutcomeUnknown
	}
	if status == 401 {
		return "", false, false, declineInvalidKey
	}
	var rf struct {
		refundRow
		Error struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &rf)
	switch {
	case rf.Error.Type == "idempotency_error": // this key already made a request
		return "", false, false, errOutcomeUnknown
	case status >= 400 && status < 500 && (rf.Error.Code != "" || rf.Error.Type != ""): // Stripe's own refusal
		logf("stripe: refund on %s refused: %d %s", maskRef(pi), status, scrubRefs(firstNonEmpty(rf.Error.Code, rf.Error.Type)))
		return "", false, stripeTooLarge(rf.Error.Code), declineRefundDenied
	case status != 200 || rf.Error.Code != "" || rf.Error.Type != "": // not an answer of Stripe
		return "", false, false, errOutcomeUnknown
	}
	reason = refundVerdict(rf.Status)
	return rf.ID, reason == "", false, reason
}

// legacyRefundKey is the v1.7.0 key; "" without an event id.
func legacyRefundKey(eventID, pi string) string {
	if eventID == "" {
		return ""
	}
	return "ut-refund-" + eventID + "-" + pi
}

// refundSale finds the original payment (refundRefs) and refunds it: one
// charge only, never split across two. With several candidate legs it moves
// on only after a definite "too large" answer; any other failure declines.
// It never guesses a charge: no reference means unknown_original_payment.
// With a per-leg refund_amount (ut-docs#6603) it hands over to refundLegs.
func refundSale(api stripeAPI, kv kvStore, links linkStore, p eventPayload) (refID, decline string) {
	rec := newOpenRefund(p)
	if len(rec.PIs) == 0 { // the till names none: the sale's link does
		rec.PIs = refundRefs(kv, links, p, "sale_pi:")
	}
	return refundBook{kv: kv, blobs: links.blobs}.run(rec, func(t refundTry) (string, string) {
		if p.Reversal && p.AuthorizeRequestID != "" {
			t.reversal = "reversal:" + p.AuthorizeRequestID
		}
		// Before any part of a split refund is sent.
		t.blocked = settleOlder(api, p, refundRefs(kv, links, p, "sale_pi:"), &t)
		if perLegMode(p) {
			return refundLegs(api, p, t)
		}
		return refundWhole(api, kv, links, p, t)
	})
}

func refundWhole(api stripeAPI, kv kvStore, links linkStore, p eventPayload, t refundTry) (refID, decline string) {
	refs := refundRefs(kv, links, p, "sale_pi:")
	if len(refs) == 0 {
		if t.earlier {
			return "", errOutcomeUnknown
		}
		return "", declineUnknownOriginal
	}
	last := declineRefundDenied
	for _, pi := range refs {
		id, done, tooLarge, reason := refundOne(api, pi, p.Amount, legacyRefundKey(p.EventID, pi), t)
		if done {
			logf("stripe: REFUNDED %d on %s (%s)", p.Amount, maskRef(pi), maskRef(id))
			return id, ""
		}
		if p.Reversal && reason != errOutcomeUnknown {
			if wasHeld, released := releaseHeldReversal(api, pi, p.EventID); released {
				logf("stripe: RELEASED the hold on %s", maskRef(pi))
				return pi, ""
			} else if wasHeld {
				return "", errOutcomeUnknown
			}
		}
		last = reason
		if !tooLarge {
			return "", reason
		}
	}
	return "", last
}
