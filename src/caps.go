package main

// Capabilities of the server-driven Terminal flow that need no core change
// (card #8550 slices, epic #8546). Untagged: `go test` drives them against
// capfake_test.go, a loopback built from Stripe's documented API. Everything
// here is off unless a setting turns it on, so the legacy flow is unchanged.
//
// Documented (docs.stripe.com, read 2026-12-17):
//   - capture_method=manual: the reader authorises, the PaymentIntent waits in
//     requires_capture, POST /v1/payment_intents/{id}/capture captures it
//     (default: the full amount_capturable); an uncaptured hold is released by
//     cancelling the PaymentIntent.
//   - process_payment_intent process_config: skip_tipping,
//     enable_customer_cancellation, tipping[amount_eligible].
//   - on-reader tip: after confirmation the PaymentIntent amount includes the
//     tip and amount_details.tip.amount carries it (0 = tipping on, none picked).
//   - a customer pressing the reader's cancel button ends the action failed
//     with failure_code customer_canceled.

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

const (
	declineCaptureFailed    = "capture_failed"
	declineCustomerCanceled = "customer_canceled"
)

// processConfig is the extra form for process_payment_intent ("" = none).
func (c *terminalCharger) processConfig() string {
	var s string
	if skip, base := c.tipBasis(); skip {
		s += "&process_config[skip_tipping]=true"
	} else if base > 0 {
		s += fmt.Sprintf("&process_config[tipping][amount_eligible]=%d", base)
	}
	if c.customerCancel {
		s += "&process_config[enable_customer_cancellation]=true"
	}
	return s
}

// tipFor returns the tip to pass to the till. Stripe adds the tip to the
// PaymentIntent amount, so a tip is only believed when total == sale + tip;
// anything else (a negative tip, a total that does not add up) reports no tip.
// The card was charged what Stripe says either way: this only decides what the
// till is told, it never turns an approval into a decline.
func tipFor(total, sale, tip int64) int64 {
	if tip <= 0 || total != sale+tip {
		return 0
	}
	return tip
}

// validReceiptEmail: a plain single address, no whitespace or control
// characters, one "@", a dot in the domain, at most 254 bytes. It goes into a
// form body, so anything odd is refused rather than escaped.
func validReceiptEmail(e string) bool {
	if e == "" || len(e) > 254 || strings.Count(e, "@") != 1 {
		return false
	}
	for _, r := range e {
		if r <= 0x20 || r == 0x7f || r > 0x7e {
			return false
		}
	}
	at := strings.IndexByte(e, '@')
	local, domain := e[:at], e[at+1:]
	return local != "" && strings.Contains(domain, ".") && !strings.HasPrefix(domain, ".") && !strings.HasSuffix(domain, ".")
}

// captureHeld captures a PaymentIntent the reader authorised (manual capture).
// done=true carries the final verdict. A capture that fails releases the hold
// (cancel) and only then declines capture_failed; if the release cannot be
// shown, the verdict is outcome_unknown, never a guessed decline.
func (c *terminalCharger) captureHeld(pi string) (outcome, bool) {
	// No call starts after hardDeadline (the host gate kills the call at
	// 30 s): a spent budget is outcome_unknown, and the retry reads the
	// PaymentIntent before anything else.
	unknown := refused("outcome_unknown")
	if !c.inBudget() {
		return unknown, true
	}
	switch c.status(pi) {
	case "succeeded":
		return c.approvedOutcome(pi), true
	case "requires_capture":
	default:
		return unknown, true
	}
	if !c.inBudget() {
		return unknown, true
	}
	c.api.call("POST", "/v1/payment_intents/"+url.PathEscape(pi)+"/capture", "", "ut-cap-"+pi)
	if !c.inBudget() {
		return unknown, true
	}
	switch c.status(pi) {
	case "succeeded":
		return c.approvedOutcome(pi), true
	case "requires_capture":
		if !c.inBudget() {
			return unknown, true
		}
		c.api.call("POST", "/v1/payment_intents/"+url.PathEscape(pi)+"/cancel", "", "")
		if !c.inBudget() {
			return unknown, true
		}
		if c.status(pi) == "canceled" {
			return refused(declineCaptureFailed), true
		}
	}
	return unknown, true
}

// inBudget reports whether another call may still start (hardDeadline).
func (c *terminalCharger) inBudget() bool { return c.elapsed() < hardDeadline }

func (c *terminalCharger) approvedOutcome(pi string) outcome {
	out := outcome{approved: true, authCode: pi, tip: tipFor(c.lastTotal, c.amount, c.lastTip)}
	if c.slip && c.inDetailBudget() {
		if i, reason := readPI(c.api, pi); reason == "" {
			out.slip = cardSlip(i.Card)
		}
	}
	return out
}

// readerFailureCode returns the reader action's failure_code when the action
// ended failed, else "" (also when the read failed).
func (c *terminalCharger) readerFailureCode() string {
	body, _, ok := c.api.call("GET", "/v1/terminal/readers/"+url.PathEscape(c.readerID), "", "")
	if !ok {
		return ""
	}
	var r struct {
		Action *struct {
			Status      string `json:"status"`
			FailureCode string `json:"failure_code"`
		} `json:"action"`
	}
	if json.Unmarshal(body, &r) != nil || r.Action == nil || r.Action.Status != "failed" {
		return ""
	}
	return r.Action.FailureCode
}
