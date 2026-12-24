package main

// The Stripe Terminal (card-present) authorize flow. No //go:build tag: it
// talks to Stripe, the clock and plugin storage only through the small
// interfaces below, so `go test` drives it with fakes (terminal_test.go)
// while main.go wires the real host functions in the wasip1 build.
//
// Why the deadlines (ut-docs#6304): universal-till gives a payment
// authorize call 30 s (paymentGateTimeout in internal/plugins/
// wasm_runtime.go), then kills the plugin and shows the sale unpaid. A
// reader left waiting past that point would still take a late tap, and the
// customer would be charged for a sale the till shows unpaid. So the flow
// gives the customer pollBudget to tap, then cancels the reader action AND
// the PaymentIntent (a cancelled PaymentIntent can never be charged), then
// re-checks until hardDeadline — all inside the gate, measured from the
// plugin's own start (time spent queueing for a call slot also counts
// against the host's 30 s, hence the margin). If the payment went through
// anyway it is approved, never dropped. If the outcome is still unknown
// the decline says so (outcome_unknown) and the PaymentIntent stays on
// record under the till's request id: the till sends the SAME id when the
// cashier taps Pay again on the same basket (ut-docs#1762), and the retry
// resolves that PaymentIntent before it would ever start a second charge.

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	pollBudget   = 18 * time.Second // customer's time to tap
	hardDeadline = 24 * time.Second // last call starts by now; host gate is 30 s, and a slow call or cold start eats the rest
	pollInterval = time.Second
)

// stripeAPI performs one Stripe request. ok is false only on a transport
// failure; an API error still returns its body and its HTTP status (0 when
// unknown). idemKey, when not empty, is sent as the Idempotency-Key header.
type stripeAPI interface {
	call(method, path, form, idemKey string) (body []byte, status int, ok bool)
}

// declineInvalidKey is the reason for HTTP 401: Stripe refused the secret key
// (wrong, revoked or expired). Only the status tells it apart reliably, and
// Stripe's message echoes a masked key, so it is never logged (ut-docs#6570).
const declineInvalidKey = "invalid_secret_key"

type clock interface {
	now() time.Time
	sleep(time.Duration)
}

// outcome is the flow's verdict; main.go turns it into approve()/decline().
type outcome struct {
	approved bool
	authCode string // PaymentIntent id when approved
	// notCharged: Stripe confirmed that this try took no money. run() keeps it
	// only when the earlier tries of the request are settled as well.
	notCharged bool
	reason     string // decline code otherwise
	tip        int64  // on-reader tip in minor units, 0 when none (read back from Stripe)
	slip       string // card lines for the customer receipt (receipt.go), "" when none
	held       bool   // authorised, NOT captured (holds.go)
	// Unix time the hold ends; estimated when Stripe did not state it.
	captureBefore          int64
	captureBeforeEstimated bool
}

type terminalCharger struct {
	api       stripeAPI
	clk       clock
	kv        kvStore
	sk        string
	currency  string
	readerID  string
	hostMode  string // "test"/"live" when the credential is host-supplied (ADR-0260): the reader must match
	requestID string // the till's authorize event id; "" on an older till
	storeID   string // the till's shop id, for metadata ut_store; "" when not sent
	seq       int    // the try of this request (attemptEntry.Seq), set by charge
	amount    int64
	start     time.Time

	// Capabilities (caps.go). All off by default: the legacy behaviour.
	manual         bool   // capture_method=manual, captured inside the call after authorisation
	tipOff         bool   // process_config[skip_tipping]=true: never show the reader's tip screen
	tillTip        bool   // the amount already includes a tip taken on the till: no second tip screen
	tipEligible    *int64 // process_config[tipping][amount_eligible]; nil = the whole amount
	customerCancel bool   // process_config[enable_customer_cancellation]=true
	receiptEmail   string // PaymentIntent receipt_email (validated; never logged)
	slip           bool   // read the card lines back for the printed receipt
	hold           bool   // authorise only: approve on requires_capture and leave it held (holds.go)

	lastStatus         string // status of the latest PaymentIntent read
	lastTotal, lastTip int64  // PaymentIntent amount and amount_details.tip.amount from the latest read
}

// PaymentIntent outcomes this flow distinguishes.
const (
	piPaid      = "paid"
	piCancelled = "cancelled"
	piUnknown   = "unknown"
)

// retryStartBudget: settling an earlier attempt can take most of the gate;
// past this point a fresh charge would be cancelled almost at once, so the
// retry declines and the cashier's next tap starts clean.
const retryStartBudget = 6 * time.Second

func (c *terminalCharger) elapsed() time.Duration { return c.clk.now().Sub(c.start) }

// paid turns "the card was authorised" into the final verdict. With manual
// capture the money is only held until captured (caps.go captureHeld).
func (c *terminalCharger) paid(pi string) outcome {
	if c.hold {
		return c.heldOutcome(pi)
	}
	// Held money is never reported as paid, also when an earlier try of this
	// request was a hold or used manual capture.
	if c.manual || c.lastStatus == statusHeld {
		if o, done := c.captureHeld(pi); done {
			return o
		}
	}
	return c.approvedOutcome(pi)
}

func refused(reason string) outcome { return outcome{reason: reason} }

// ended: Stripe confirmed that this try took no money (cancelled, refused, or
// never created).
func ended(reason string) outcome { return outcome{reason: reason, notCharged: true} }

// stripeError is the error object of a Stripe API response; present when
// any of its fields is set (some errors carry no code).
type stripeError struct {
	Code    string `json:"code"`
	Type    string `json:"type"`
	Message string `json:"message"`
}

func (e stripeError) present() bool { return e.Code != "" || e.Type != "" || e.Message != "" }

// run makes the charge. Any refusal but outcome_unknown is certain, so it also
// closes the attempt.
func (c *terminalCharger) run() outcome {
	if out, done := c.settleEarlier(); done {
		return c.confirmed(out)
	}
	return c.confirmed(c.closed(c.charge()))
}

// confirmed keeps notCharged only when it holds for every try of the request:
// never for network_error (the contract leaves it out) or an unknown, never
// without a request id, and never when the record of earlier tries cannot be read.
func (c *terminalCharger) confirmed(out outcome) outcome {
	if out.approved || out.reason == "network_error" || out.reason == errOutcomeUnknown || c.requestID == "" {
		out.notCharged = false
	} else if _, err := readAttempts(c.kv); err != nil {
		out.notCharged = false
	}
	return out
}

// settleEarlier looks up the payment an earlier try of this request left open,
// before anything else is asked or refused. done: out is the answer (paid, not
// known, or settled too late to start again). A late tap that went through is
// this sale's payment.
func (c *terminalCharger) settleEarlier() (out outcome, done bool) {
	rec, _ := findAttempt(c.kv, c.requestID)
	if !rec.open() {
		return outcome{}, false
	}
	if rec.Reader != "" {
		defer func(id string) { c.readerID = id }(c.readerID)
		c.readerID = rec.Reader
	}
	switch c.settle(rec.Ref, true, c.readerID != "") {
	case piPaid:
		return c.closed(c.paid(rec.Ref)), true
	case piCancelled:
		out = c.closed(ended("previous_attempt_settled"))
		return out, c.elapsed() > retryStartBudget
	}
	return refused(errOutcomeUnknown), true
}

// closed marks the attempt as done when out is a certain refusal. The next try
// then starts a new payment under a new key.
func (c *terminalCharger) closed(out outcome) outcome {
	if rec, _ := findAttempt(c.kv, c.requestID); rec.open() && !out.approved && out.reason != errOutcomeUnknown {
		rec.Done = true
		rec.Seq++
		_ = putAttempt(c.kv, rec) // still open then: the next try reads that it ended
	}
	return out
}

func (c *terminalCharger) charge() outcome {
	// 0. Host mode guard (ADR-0260 s5): a read-only GET of the reader; a
	// livemode that differs from the host mode refuses BEFORE any payment call.
	if c.hostMode != "" {
		if reason := c.checkReaderMode(); reason != "" {
			return ended(reason)
		}
	}
	rec, _ := findAttempt(c.kv, c.requestID)
	rec = attemptEntry{ID: c.requestID, Seq: rec.Seq}
	c.seq = rec.Seq

	// 1. Create a card_present PaymentIntent (auto-captured on success).
	idem := ""
	if c.requestID != "" {
		idem = fmt.Sprintf("ut-%s-%d", c.requestID, rec.Seq)
	}
	captureMethod := "automatic"
	if c.manual || c.hold {
		captureMethod = "manual"
	}
	form := fmt.Sprintf("amount=%d&currency=%s&payment_method_types[]=card_present&capture_method=%s", c.amount, c.currency, captureMethod)
	if c.hold {
		// Lets the shop raise the hold later when the card allows it
		// (docs.stripe.com/terminal/features/incremental-authorizations).
		form += "&payment_method_options[card_present][request_incremental_authorization_support]=true&metadata[ut_hold]=1"
	}
	if validReceiptEmail(c.receiptEmail) {
		form += "&receipt_email=" + url.QueryEscape(c.receiptEmail)
	}
	if c.requestID != "" {
		form += "&metadata[ut_request_id]=" + url.QueryEscape(c.requestID)
	}
	if storeIDRe.MatchString(c.storeID) {
		form += "&metadata[ut_store]=" + c.storeID
	}
	body, status, ok := c.api.call("POST", "/v1/payment_intents", form, idem)
	if !ok {
		// Keep the key: Stripe returns the same PaymentIntent if this
		// request did create one.
		return refused("network_error")
	}
	if status == 401 {
		return ended(hostKeyReason(declineInvalidKey, c.hostMode))
	}
	var pi struct {
		ID    string      `json:"id"`
		Error stripeError `json:"error"`
	}
	_ = json.Unmarshal(body, &pi)
	if pi.ID == "" {
		// Stripe replays a stored error for the same Idempotency-Key for
		// 24 h; move on to a new key so a retry can succeed. An unprocessed
		// card_present PaymentIntent can't be charged, so this is safe.
		_ = putAttempt(c.kv, attemptEntry{ID: c.requestID, Seq: rec.Seq + 1})
		return ended(firstNonEmpty(pi.Error.Code, "create_failed"))
	}
	rec.Ref, rec.Reader = pi.ID, c.readerID
	rec.At = c.clk.now().Unix()
	if putAttempt(c.kv, rec) != nil {
		// Without a record the next try could not find this payment, so it does
		// not go to the reader. The same key may have given back the payment of
		// an earlier try that a reader did show: it may be paid.
		switch c.settle(pi.ID, false, false) {
		case piPaid:
			return c.paid(pi.ID)
		case piCancelled:
			return ended(declineStartFailed)
		}
		return refused(errOutcomeUnknown)
	}

	// A cancel that came before the payment was stored: it never reaches the reader.
	if cancelForRun(c.kv, c.requestID, c.seq, c.start) {
		return c.stop(pi.ID, false)
	}

	// 2. Tell the reader to collect + process the payment. One PaymentIntent is
	// handed to a reader once, so its id is the key.
	body, status, ok = c.api.call("POST", "/v1/terminal/readers/"+c.readerID+"/process_payment_intent", "payment_intent="+pi.ID+c.processConfig(), "ut-proc-"+pi.ID)
	var rd struct {
		Error stripeError `json:"error"`
	}
	if ok {
		_ = json.Unmarshal(body, &rd)
	}
	if !ok || rd.Error.present() {
		// The reader refused (or we can't tell): cancel the PaymentIntent so
		// nothing collects it later. A definite refusal means this reader is
		// not showing our payment — never cancel_action whatever it is doing.
		// terminal_reader_timeout is Stripe's documented false negative: the
		// reader may have the payment, so stop its prompt too. The same goes
		// for a 5xx, whatever its body says.
		switch c.settle(pi.ID, false, !ok || status >= 500 || rd.Error.Code == "terminal_reader_timeout") {
		case piPaid:
			return c.paid(pi.ID)
		case piCancelled:
			if !ok {
				return refused("network_error")
			}
			return ended(firstNonEmpty(rd.Error.Code, rd.Error.Type, "reader_error"))
		default:
			return refused("outcome_unknown")
		}
	}

	// 3. Test mode: present a simulated card so the PI can complete.
	if strings.HasPrefix(c.sk, "sk_test_") {
		c.api.call("POST", "/v1/test_helpers/terminal/readers/"+c.readerID+"/present_payment_method", "", "")
	}

	// 4. Give the customer pollBudget to tap.
	for c.elapsed() < pollBudget {
		st, declined := c.state(pi.ID)
		switch classify(st) {
		case piPaid:
			return c.paid(pi.ID)
		case piCancelled:
			return ended(declineCancelled)
		}
		if cancelForRun(c.kv, c.requestID, c.seq, c.start) {
			return c.stop(pi.ID, true)
		}
		if declined != "" && st == "requires_payment_method" && c.readerActionFailed() {
			// The card was declined and the reader gave up on this payment
			// (action.status failed; ut-docs#6440): stop it and cancel, then
			// report Stripe's reason now instead of waiting out the poll. A
			// soft decline the reader is still handling (chip-and-PIN
			// prompt) has an action still in progress and keeps polling. A
			// tap that slipped in is still approved.
			switch c.settle(pi.ID, false, true) {
			case piPaid:
				return c.paid(pi.ID)
			case piCancelled:
				return ended(declined)
			}
			return refused("outcome_unknown")
		}
		if c.customerCancel && st == "requires_payment_method" && declined == "" && c.customerCancelled(pi.ID) {
			// The customer pressed the reader's cancel button (documented
			// failure_code customer_canceled): stop and cancel, a tap that
			// slipped in is still approved.
			switch c.settle(pi.ID, false, true) {
			case piPaid:
				return c.paid(pi.ID)
			case piCancelled:
				return ended(declineCancelled)
			}
			return refused("outcome_unknown")
		}
		c.clk.sleep(pollInterval)
	}

	// 5. Out of time: stop the reader, then report what really happened.
	// The poll just read the status, so go straight to cancelling.
	switch c.settle(pi.ID, false, true) {
	case piPaid:
		return c.paid(pi.ID)
	case piCancelled:
		return ended("reader_timeout")
	}
	return refused("outcome_unknown")
}

// stop ends pi after a cancel was asked: a tap that went through is still paid.
func (c *terminalCharger) stop(pi string, onReader bool) outcome {
	switch c.settle(pi, false, onReader) {
	case piPaid:
		return c.paid(pi)
	case piCancelled:
		return ended(declineCancelled)
	}
	return refused(errOutcomeUnknown)
}

// readerActionFailed reports whether the reader's current action ended
// failed (GET /v1/terminal/readers/{id}, action.status).
func (c *terminalCharger) readerActionFailed() bool {
	body, _, ok := c.api.call("GET", "/v1/terminal/readers/"+c.readerID, "", "")
	if !ok {
		return false
	}
	var r struct {
		Action *struct {
			Status string `json:"status"`
		} `json:"action"`
	}
	_ = json.Unmarshal(body, &r)
	return r.Action != nil && r.Action.Status == "failed"
}

// status reads a PaymentIntent's status; "" when the request failed.
func (c *terminalCharger) status(pi string) string {
	st, _ := c.state(pi)
	return st
}

// state reads a PaymentIntent's status plus, when the last attempt on the
// reader was declined, Stripe's reason (decline_code, else code) from
// last_payment_error; "" when none or the request failed.
func (c *terminalCharger) state(pi string) (status, declined string) {
	body, _, ok := c.api.call("GET", "/v1/payment_intents/"+pi, "", "")
	if !ok {
		return "", ""
	}
	var p struct {
		Status string `json:"status"`
		Amount int64  `json:"amount"`
		Detail *struct {
			Tip *struct {
				Amount *int64 `json:"amount"`
			} `json:"tip"`
		} `json:"amount_details"`
		Last *struct {
			Code        string `json:"code"`
			DeclineCode string `json:"decline_code"`
		} `json:"last_payment_error"`
	}
	_ = json.Unmarshal(body, &p)
	c.lastStatus = p.Status
	if p.Amount > 0 {
		c.lastTotal, c.lastTip = p.Amount, 0
		if p.Detail != nil && p.Detail.Tip != nil && p.Detail.Tip.Amount != nil {
			c.lastTip = *p.Detail.Tip.Amount
		}
	}
	if p.Last != nil {
		declined = firstNonEmpty(p.Last.DeclineCode, p.Last.Code, "card_declined")
	}
	return p.Status, declined
}

// classify maps a PaymentIntent status to this flow's outcomes.
// requires_capture means the card was authorised; paid() then captures it, or
// reports it as held when the till asked for a hold. It is never "paid" as is.
func classify(status string) string {
	switch status {
	case "succeeded", "requires_capture":
		return piPaid
	case "canceled":
		return piCancelled
	}
	return piUnknown
}

// settle makes sure pi can no longer be charged, or finds out it already
// was: cancel the reader action (when cancelReader) and the PaymentIntent,
// then re-check until hardDeadline. A PaymentIntent that is processing
// (the card was tapped) refuses the cancel and resolves to succeeded or
// back to collectable. readFirst: check the status before cancelling.
func (c *terminalCharger) settle(pi string, readFirst, cancelReader bool) string {
	if readFirst {
		if s := classify(c.status(pi)); s != piUnknown {
			return s
		}
	}
	if cancelReader {
		c.api.call("POST", "/v1/terminal/readers/"+c.readerID+"/cancel_action", "", "")
	}
	for {
		// Re-sent each round: a processing PaymentIntent refuses the cancel,
		// but one whose card was declined goes back to collectable.
		body, _, ok := c.api.call("POST", "/v1/payment_intents/"+pi+"/cancel", "", "")
		if ok {
			var p struct {
				Status string `json:"status"`
			}
			_ = json.Unmarshal(body, &p)
			if p.Status == "canceled" {
				return piCancelled
			}
		}
		if s := classify(c.status(pi)); s != piUnknown {
			return s
		}
		// Never start a call that could still be running when the host's
		// gate closes: a verdict the till never receives is lost.
		if c.elapsed()+pollInterval >= hardDeadline {
			return piUnknown
		}
		c.clk.sleep(pollInterval)
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// checkReaderMode returns "" when the reader's livemode equals the host mode,
// else reader_mode_mismatch (also when livemode is missing: not provable).
func (c *terminalCharger) checkReaderMode() string {
	body, status, ok := c.api.call("GET", "/v1/terminal/readers/"+url.PathEscape(c.readerID), "", "")
	switch {
	case !ok:
		return "network_error"
	case status == 401:
		return hostKeyReason(declineInvalidKey, c.hostMode)
	case status == 404:
		return "reader_unreachable"
	case status != 200:
		return "reader_error"
	}
	var r struct {
		Livemode *bool `json:"livemode"`
	}
	if json.Unmarshal(body, &r) != nil || r.Livemode == nil || !modeMatches(c.hostMode, *r.Livemode) {
		return declineReaderModeMismatch
	}
	return ""
}
