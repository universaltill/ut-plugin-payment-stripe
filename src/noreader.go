package main

// No-reader path. A shop that expects a card tap must never silently take a
// fake test payment: with no reader id the legacy `stripe` entry declines
// `no_reader_chosen` and charges nothing. The built-in Stripe test card
// (pm_card_visa / pm_card_chargeDeclined) is reachable ONLY when the global
// setting `stripe_test_card_without_reader` is on AND the call is in test mode.
// Untagged so `go test` covers it; main.go only wires the host.

import (
	"fmt"
	"strings"
)

const (
	declineNoReaderChosen = "no_reader_chosen"
	routeTerminal         = "terminal"
	routeNoReader         = "no_reader"
)

// route says where an authorize call goes: a reader id always means the
// Terminal flow (never a test card), none means the no-reader path.
func route(readerID string) string {
	if readerID != "" {
		return routeTerminal
	}
	return routeNoReader
}

func isTestKey(sk string) bool {
	return strings.HasPrefix(sk, "sk_test_") || strings.HasPrefix(sk, "rk_test_")
}

// testCardAllowed: explicit setting on AND test mode. With a host credential
// (hostMode not empty, ADR-0260) the mode the cloud stated decides, never the
// look of the token (ut-docs#8234); an own key is judged by its prefix. Live
// never.
func testCardAllowed(sk, hostMode, flag string) bool {
	if !truthy(flag) {
		return false
	}
	if hostMode != "" {
		return hostMode == "test"
	}
	return isTestKey(sk)
}

// chargeWithoutReader returns the PaymentIntent id when approved, else the
// decline reason. Without the explicit setting no Stripe request is made. The
// Idempotency-Key is the till's request id: a retry replays the first answer
// instead of charging again ("" on an old till that sends no id).
func chargeWithoutReader(api stripeAPI, sk, hostMode, flag, currency string, amount int64, requestID string) (id, reason string) {
	if !testCardAllowed(sk, hostMode, flag) {
		return "", declineNoReaderChosen
	}
	paymentMethod := "pm_card_visa"
	if amount%100 == 13 {
		paymentMethod = "pm_card_chargeDeclined"
	}
	form := fmt.Sprintf(
		"amount=%d&currency=%s&payment_method=%s&confirm=true&automatic_payment_methods[enabled]=true&automatic_payment_methods[allow_redirects]=never",
		amount, currency, paymentMethod)
	key := ""
	if requestID != "" {
		key = fmt.Sprintf("ut-testcard-%s-%d", requestID, amount)
	}
	body, status, ok := api.call("POST", "/v1/payment_intents", form, key)
	return onlineDecision(status, ok, body)
}
