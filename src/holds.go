package main

// Pre-authorisation and later capture (ut-docs#8563). The authorize call with
// "hold": true authorises the card and leaves the money held; these hooks
// finish it. Documented (read 2026-12-24):
//   - docs.stripe.com/terminal/payments/collect-card-payment#capture-payment:
//     capture_method=manual, "must manually capture within two days or the
//     authorization expires and funds are released".
//   - docs.stripe.com/api/payment_intents/capture: amount_to_capture <= the
//     authorised amount, the rest is released (final_capture defaults true).
//   - docs.stripe.com/terminal/features/incremental-authorizations: a capture
//     ABOVE the hold makes Stripe try to authorise more. This plugin never does
//     that silently: raising a hold is its own hook.
//   - docs.stripe.com/api/payment_intents/cancel: cancelling a
//     requires_capture PaymentIntent releases the hold.
//   - docs.stripe.com/api/charges/object card_present.capture_before: when the
//     hold ends.
//
// Rules: read first, refuse before any money call; after a money call the
// verdict comes from reading the PaymentIntent back; what cannot be read, or a
// lost or 5xx answer that left no trace yet, is outcome_unknown.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

const (
	declineHoldNotSupported = "hold_not_supported"
	errOutcomeUnknown       = "outcome_unknown"
	// The contract's two definitive codes for .capture and .release
	// (ut-docs reference/payment-provider-contract.md, proposed 2026-12-24):
	// said only when Stripe's own state shows it. "reason" tells the log why.
	errStillHeld = "still_held"
	errHoldGone  = "hold_gone"

	statusHeld     = "requires_capture"
	statusCaptured = "succeeded"
	statusCanceled = "canceled"

	holdWindow = 2 * 24 * time.Hour // when Stripe states no capture_before
	holdWarnAt = 12 * time.Hour     // expires_soon from here on
)

// holdRefused: a hold request this call cannot keep must be refused before any
// Stripe call. Charging instead would take money the shop only asked to hold.
func holdRefused(evType string, p eventPayload, capsOn bool) bool {
	return p.Hold && strings.HasSuffix(evType, ".authorize") && (!capsOn || isTapEvent(evType))
}

// holdEnds is when the hold expires; estimated when Stripe did not say.
func holdEnds(i piInfo) (unix int64, estimated bool) {
	if i.Card.CaptureBefore > 0 {
		return i.Card.CaptureBefore, false
	}
	from := i.ChargedAt
	if from <= 0 {
		from = nowFn().Unix()
	}
	return from + int64(holdWindow/time.Second), true
}

// idemKey joins the parts of an Idempotency-Key; an empty request id is left
// out. The request id makes a new attempt a new request: Stripe replays a
// stored error for a reused key for at least 24 h.
func idemKey(parts ...string) string {
	if n := len(parts) - 1; n >= 0 && len(parts[n]) > 128 { // Stripe: at most 255 characters
		sum := sha256.Sum256([]byte(parts[n]))
		parts = append(append([]string{}, parts[:n]...), hex.EncodeToString(sum[:]))
	}
	var keep []string
	for _, p := range parts {
		if p != "" {
			keep = append(keep, p)
		}
	}
	return strings.Join(keep, "-")
}

// expiryFields words when the hold ends (RFC 3339, UTC).
func expiryFields(m map[string]any, unix int64, estimated bool) {
	m["expires_at"] = time.Unix(unix, 0).UTC().Format(time.RFC3339)
	m["expires_at_estimated"] = estimated
}

// stillHeld: Stripe confirmed that the hold stands and nothing was captured.
func stillHeld(i piInfo, why string) []byte {
	return hookFail(errStillHeld, map[string]any{"reason": why, "status": i.Status, "held_amount": i.Capturable})
}

func sameCurrency(asked, have string) bool {
	return asked == "" || strings.EqualFold(strings.TrimSpace(asked), have)
}

// holdStatusAnswer is capture op "status": read-only.
func holdStatusAnswer(api stripeAPI, p eventPayload) []byte {
	if !validPIRef(p.TransactionRef) {
		return hookFail("invalid_transaction_ref", nil)
	}
	i, reason := readPI(api, p.TransactionRef)
	if reason != "" {
		return hookFail(reason, nil)
	}
	out := map[string]any{"status": i.Status, "held": i.Status == statusHeld, "currency": i.Currency,
		"held_amount": i.Capturable, "captured_amount": i.Received, "expires_soon": false}
	if i.Status == statusHeld {
		ends, est := holdEnds(i)
		left := ends - nowFn().Unix()
		if left < 0 {
			left = 0
		}
		expiryFields(out, ends, est)
		out["seconds_left"] = left
		out["expires_soon"] = left <= int64(holdWarnAt/time.Second)
		out["can_increment"] = i.Card.Incremental
	}
	return hookOK(out)
}

// indeterminate: the request may have been carried out although no usable
// answer came back. 409 means the same key is running elsewhere
// (docs.stripe.com/api/errors). 429 itself was not processed, but a lock
// timeout (docs.stripe.com/rate-limits) means another request holds this very
// payment: its result is not known yet.
func indeterminate(status int, ok bool) bool {
	return !ok || status >= 500 || status == 409 || status == 429
}

// holdExpired: Stripe says the authorization has ended
// (docs.stripe.com/error-codes, read 2026-12-24). The PaymentIntent may still
// read requires_capture for a while.
func holdExpired(body []byte) bool {
	switch apiReason(400, body) {
	case "charge_expired_for_capture", "capture_charge_authorization_expired":
		return true
	}
	return false
}

// captureAnswer takes p.Amount (required, minor units) out of a hold; the rest
// is released. It never cancels the hold and never takes more than is held.
func captureAnswer(api stripeAPI, p eventPayload) []byte {
	ref := p.TransactionRef
	if !validPIRef(ref) {
		return hookFail("invalid_transaction_ref", nil)
	}
	if p.Amount <= 0 {
		return hookFail("invalid_amount", nil)
	}
	i, reason := readPI(api, ref)
	switch {
	case reason != "":
		return hookFail(reason, nil)
	case i.Status == statusCanceled:
		return hookFail(errHoldGone, map[string]any{"status": i.Status})
	case i.Status == statusHeld && !sameCurrency(p.Currency, i.Currency):
		return stillHeld(i, "currency_mismatch")
	case i.Status == statusCaptured && sameCurrency(p.Currency, i.Currency) && i.Received == p.Amount:
		return hookOK(map[string]any{"status": i.Status, "captured_amount": i.Received})
	case i.Status == statusCaptured:
		return hookFail("already_captured", map[string]any{"status": i.Status, "captured_amount": i.Received})
	case i.Status != statusHeld:
		return hookFail("not_held", map[string]any{"status": i.Status})
	case p.Amount > i.Capturable:
		return stillHeld(i, "amount_exceeds_hold")
	}
	body, status, ok := api.call("POST", "/v1/payment_intents/"+ref+"/capture", fmt.Sprintf("amount_to_capture=%d", p.Amount),
		idemKey("ut-cap", ref, fmt.Sprint(p.Amount), p.EventID))
	i, reason = readPI(api, ref)
	switch {
	case reason != "":
		return hookFail(errOutcomeUnknown, nil)
	case i.Status == statusCaptured:
		return hookOK(map[string]any{"status": i.Status, "captured_amount": i.Received})
	case i.Status == statusCanceled, i.Status == statusHeld && ok && status < 500 && holdExpired(body):
		return hookFail(errHoldGone, map[string]any{"status": i.Status})
	case i.Status == statusHeld && status >= 400 && !indeterminate(status, ok):
		return stillHeld(i, apiReason(status, body))
	}
	return hookFail(errOutcomeUnknown, map[string]any{"status": i.Status})
}

// releaseAnswer gives a hold back to the customer. A PaymentIntent that is not
// held is never touched; one already cancelled is a success.
func releaseAnswer(api stripeAPI, p eventPayload) []byte {
	ref := p.TransactionRef
	if !validPIRef(ref) {
		return hookFail("invalid_transaction_ref", nil)
	}
	i, reason := readPI(api, ref)
	if reason != "" {
		return hookFail(reason, nil)
	}
	switch i.Status {
	case statusCanceled:
		return hookOK(map[string]any{"status": i.Status})
	case statusHeld:
	default:
		return hookFail("not_held", map[string]any{"status": i.Status})
	}
	body, status, ok := api.call("POST", "/v1/payment_intents/"+ref+"/cancel", "", idemKey("ut-rel", ref, p.EventID))
	i, reason = readPI(api, ref)
	switch {
	case reason != "":
		return hookFail(errOutcomeUnknown, nil)
	case i.Status == statusCanceled:
		return hookOK(map[string]any{"status": i.Status})
	case i.Status == statusHeld && status >= 400 && !indeterminate(status, ok):
		return stillHeld(i, apiReason(status, body))
	}
	return hookFail(errOutcomeUnknown, map[string]any{"status": i.Status})
}

// incrementAnswer raises a hold to p.Amount, the new TOTAL. A declined
// increment leaves the old hold as it was (documented).
func incrementAnswer(api stripeAPI, p eventPayload) []byte {
	ref := p.TransactionRef
	if !validPIRef(ref) {
		return hookFail("invalid_transaction_ref", nil)
	}
	if p.Amount <= 0 {
		return hookFail("invalid_amount", nil)
	}
	i, reason := readPI(api, ref)
	switch {
	case reason != "":
		return hookFail(reason, nil)
	case !sameCurrency(p.Currency, i.Currency):
		return hookFail("currency_mismatch", nil)
	case i.Status != statusHeld:
		return hookFail("not_held", map[string]any{"status": i.Status})
	case p.Amount == i.Capturable:
		return hookOK(map[string]any{"status": i.Status, "held_amount": i.Capturable})
	case p.Amount < i.Capturable:
		return hookFail("invalid_amount", map[string]any{"held_amount": i.Capturable})
	case !i.Card.Incremental:
		return hookFail("increment_not_supported", map[string]any{"held_amount": i.Capturable})
	}
	body, status, ok := api.call("POST", "/v1/payment_intents/"+ref+"/increment_authorization", fmt.Sprintf("amount=%d", p.Amount),
		idemKey("ut-inc", ref, fmt.Sprint(p.Amount), p.EventID))
	i, reason = readPI(api, ref)
	if reason != "" {
		return hookFail(errOutcomeUnknown, nil)
	}
	state := map[string]any{"status": i.Status, "held_amount": i.Capturable}
	switch {
	case i.Status == statusHeld && i.Capturable == p.Amount:
		return hookOK(state)
	case status >= 400 && !indeterminate(status, ok):
		return hookFail(apiReason(status, body), state)
	}
	return hookFail(errOutcomeUnknown, state)
}

// releaseHeldReversal undoes an approved leg that was only held: nothing was
// captured, so there is nothing to refund. wasHeld=false: not a hold, nothing
// was sent. released=false on a hold: the result is not known.
func releaseHeldReversal(api stripeAPI, pi, eventID string) (wasHeld, released bool) {
	if !validPIRef(pi) {
		return false, false
	}
	i, reason := readPI(api, pi)
	if reason != "" || i.Status != statusHeld {
		return false, false
	}
	api.call("POST", "/v1/payment_intents/"+pi+"/cancel", "", idemKey("ut-rel", pi, eventID))
	i, reason = readPI(api, pi)
	return true, reason == "" && i.Status == statusCanceled
}

// heldOutcome is the verdict for a hold once the card was authorised.
func (c *terminalCharger) heldOutcome(pi string) outcome {
	if c.lastStatus == statusCaptured {
		// A single-message card (Interac, eftpos): Stripe captured it at once
		// (docs.stripe.com/terminal/features/refunds). It is paid, not held.
		return c.approvedOutcome(pi)
	}
	out := outcome{approved: true, authCode: pi, held: true}
	info := piInfo{}
	if c.inDetailBudget() {
		if i, reason := readPI(c.api, pi); reason == "" {
			info = i
		}
	}
	if c.slip {
		out.slip = cardSlip(info.Card)
	}
	out.captureBefore, out.captureBeforeEstimated = holdEnds(info)
	return out
}

// detailBudget: nothing optional starts after this, so that reading a detail
// can never cost the till an approval it is waiting for (host gate: 30 s).
const detailBudget = 20 * time.Second

func (c *terminalCharger) inDetailBudget() bool { return c.elapsed() < detailBudget }
