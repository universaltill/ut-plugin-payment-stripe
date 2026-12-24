package main

import "encoding/json"

// declineAnswer is the JSON printed on stdout for a decline (exit 2). Core
// reads it on a non-zero exit too, so decline_code (e.g. outcome_unknown)
// reaches the till (ut-docs#6600).
func declineAnswer(amount int64, currency, reason string, notCharged bool) []byte {
	b, _ := json.Marshal(declineFields(amount, currency, reason, notCharged))
	return b
}

// notCharged: Stripe confirmed that no try of this request id took money
// (contract, "not_charged on a declined .authorize"). Only a JSON true counts.
func declineFields(amount int64, currency, reason string, notCharged bool) map[string]any {
	f := map[string]any{
		"provider": "stripe", "amount": amount, "currency": currency,
		"outcome": "declined", "decline_code": reason,
	}
	if notCharged && reason != errOutcomeUnknown {
		f["not_charged"] = true
	}
	return f
}

// approvedFields is the approve answer. Every optional field is left out when
// it has nothing to say, so an ordinary approval is byte for byte unchanged.
// tip_amount: an on-reader tip, minor units. held: authorised, NOT captured;
// expires_at is when the hold ends. receipt_text: receipt.go.
func approvedFields(amount int64, currency string, out outcome) map[string]any {
	f := map[string]any{
		"provider": "stripe", "amount": amount, "currency": currency,
		"outcome": "approved", "auth_code": out.authCode,
	}
	if out.tip > 0 {
		f["tip_amount"] = out.tip
	}
	if out.slip != "" {
		f["receipt_text"] = out.slip
	}
	if out.held {
		f["held"] = true
		expiryFields(f, out.captureBefore, out.captureBeforeEstimated)
	}
	return f
}
