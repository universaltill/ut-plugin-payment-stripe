package main

// Capability hooks without plugin storage (card #8550, epic #8546; the shapes
// are in docs/stripe-capabilities.md). Each answers one JSON object on stdout, exit 0:
// {"ok":true,...} or {"ok":false,"error":"<code>"}. Untagged, covered by
// caps_hooks_test.go against capfake_test.go (loopback built from Stripe's
// documented API; not a recording).
//
// Rules: a provider id (pi_, ch_, du_, tmc_) is never returned or logged;
// Stripe's error message is never read (it echoes the key); every id that
// enters a URL path is format-checked first; every printed value is cleaned.

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	piRefRe        = regexp.MustCompile(`^pi_[A-Za-z0-9]{1,64}$`)
	configIDRe     = regexp.MustCompile(`^tmc_[A-Za-z0-9]{1,64}$`)
	currencyCodeRe = regexp.MustCompile(`^[a-z]{3}$`)
	safeCodeRe     = regexp.MustCompile(`^[a-z0-9_]{1,48}$`)
)

const (
	maxCartLines = 50 // [U] Stripe documents no limit; a reader screen cannot show more
	maxDescRunes = 60 // [U] same
	maxCartMinor = 99_999_999
)

// nowFn is the wall clock; tests replace it.
var nowFn = time.Now

func hookOK(extra map[string]any) []byte {
	m := map[string]any{"ok": true}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

func hookFail(code string, extra map[string]any) []byte {
	m := map[string]any{"ok": false, "error": code}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

// apiReason words a non-2xx Stripe answer without reading its message.
func apiReason(status int, body []byte) string {
	switch status {
	case 401:
		return declineInvalidKey
	case 403:
		return "key_lacks_permission"
	case 404:
		return "not_found"
	}
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && safeCodeRe.MatchString(e.Error.Code) {
		return e.Error.Code
	}
	return errStripe
}

// remapKeyError rewords invalid_secret_key to invalid_host_credential when the
// call used a host credential (same rule as hostKeyReason).
func remapKeyError(b []byte, hostMode string) []byte {
	if hostMode == "" {
		return b
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil || m["error"] != declineInvalidKey {
		return b
	}
	m["error"] = declineInvalidHostCredential
	out, _ := json.Marshal(m)
	return out
}

// cleanText drops control characters and caps the rune count. Printable
// Unicode stays (a product name), unlike a card receipt value.
func cleanText(s string, max int) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == utf8.RuneError {
			continue
		}
		if n >= max {
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

// cleanASCII keeps printable ASCII only (card receipt values end up on paper).
func cleanASCII(s string, max int) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 0x20 && r < 0x7f {
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	if len(out) > max {
		out = out[:max]
	}
	return out
}

func validPIRef(ref string) bool { return piRefRe.MatchString(ref) }

// ---- receipts ---------------------------------------------------------------

// receiptAnswer: op "" / "read" returns the card block Stripe requires on an
// EMV receipt (account type, application name, AID are REQUIRED; ARC,
// cryptogram, TVR, TSI optional) read from the charge's card_present details;
// op "send" emails Stripe's own receipt by setting receipt_email on the
// PaymentIntent (documented: "update the PaymentIntent's receipt_email").
// Stripe does not send receipts for test-mode keys.
func receiptAnswer(api stripeAPI, p eventPayload) []byte {
	ref := p.TransactionRef
	if !validPIRef(ref) {
		return hookFail("invalid_transaction_ref", nil)
	}
	if p.Op == "send" {
		if !validReceiptEmail(p.Email) {
			return hookFail("invalid_email", nil)
		}
		body, status, ok := api.call("POST", "/v1/payment_intents/"+ref, "receipt_email="+url.QueryEscape(p.Email), "")
		if !ok {
			return hookFail("network_error", nil)
		}
		if status != 200 {
			return hookFail(apiReason(status, body), nil)
		}
		if i, ok := parsePI(body); ok && i.Livemode != nil && !*i.Livemode {
			return hookOK(map[string]any{"sent": false, "test_mode": true})
		}
		return hookOK(map[string]any{"sent": true})
	}
	i, reason := readPI(api, ref)
	if reason != "" {
		return hookFail(reason, nil)
	}
	r := i.Card.Receipt
	card := map[string]any{}
	for _, f := range []struct {
		key, val string
		max      int
	}{
		{"brand", i.Card.Brand, 24}, {"read_method", i.Card.ReadMethod, 32}, {"account_type", r.AccountType, 24},
		{"application_name", r.AppName, 32}, {"aid", r.AID, 32}, {"auth_code", r.AuthCode, 16}, {"arc", r.ARC, 8},
		{"cryptogram", r.Cryptogram, 32}, {"verification", r.CVM, 32}, {"tvr", r.TVR, 16}, {"tsi", r.TSI, 8},
	} {
		if v := slipValue(f.val, f.max); v != "" {
			card[f.key] = v
		}
	}
	if isLast4(i.Card.Last4) {
		card["last4"] = i.Card.Last4
	}
	if len(card) == 0 {
		return hookFail("no_card_details", nil)
	}
	extra := map[string]any{"card": card}
	if t := cardSlip(i.Card); t != "" {
		extra["receipt_text"] = t // the same lines as on the approve answer, for a reprint
	}
	return hookOK(extra)
}

// ---- customer display (set_reader_display) -------------------------------------

type cartLine struct {
	Description string `json:"description"`
	Quantity    int64  `json:"quantity"` // 0 = 1
	Amount      int64  `json:"amount"`   // the LINE total in minor units
}

type cartIn struct {
	Currency string     `json:"currency"`
	Lines    []cartLine `json:"lines"`
	Tax      int64      `json:"tax"`
	Total    int64      `json:"total"`
}

// cartForm validates the cart and returns the set_reader_display form. The
// reader only DISPLAYS these numbers (docs: the total passed does not control
// the amount charged), so the total must equal the lines plus tax: a screen
// that disagrees with the charge is refused. Quantity is folded into the
// description ("3 x Donut") and sent as 1, because whether Stripe's `amount`
// is a unit or a line price is not stated [U].
func cartForm(c *cartIn) (string, bool) {
	if c == nil || len(c.Lines) == 0 || len(c.Lines) > maxCartLines {
		return "", false
	}
	cur := strings.ToLower(strings.TrimSpace(c.Currency))
	if !currencyCodeRe.MatchString(cur) || c.Tax < 0 || c.Tax > maxCartMinor || c.Total < 0 || c.Total > maxCartMinor {
		return "", false
	}
	var sum int64 = c.Tax
	var b strings.Builder
	b.WriteString("type=cart&cart[currency]=" + cur)
	for i, l := range c.Lines {
		q := l.Quantity
		if q == 0 {
			q = 1
		}
		if q < 0 || q > 999 || l.Amount < 0 || l.Amount > maxCartMinor {
			return "", false
		}
		desc := cleanText(l.Description, maxDescRunes)
		if desc == "" {
			return "", false
		}
		if q > 1 {
			desc = cleanText(fmt.Sprintf("%d x %s", q, desc), maxDescRunes)
		}
		sum += l.Amount
		fmt.Fprintf(&b, "&cart[line_items][%d][description]=%s&cart[line_items][%d][amount]=%d&cart[line_items][%d][quantity]=1",
			i, url.QueryEscape(desc), i, l.Amount, i)
	}
	if sum != c.Total {
		return "", false
	}
	fmt.Fprintf(&b, "&cart[tax]=%d&cart[total]=%d", c.Tax, c.Total)
	return b.String(), true
}

// readerNow is the part of a Terminal reader the hooks need.
type readerNow struct {
	online     bool
	location   string
	actionType string
	running    bool // an action is in progress
	body       []byte
}

// busy: an action is running that a new screen would disturb. A cart on display
// is an action in progress too, but it is meant to be replaced.
func (r readerNow) busy() bool { return r.running && r.actionType != actionDisplay }

const actionDisplay = "set_reader_display"

// readerView reads a reader. With a host mode a reader of the other mode is
// refused (ADR-0260 s5).
func readerView(api stripeAPI, id, hostMode string) (readerNow, string) {
	body, status, ok := api.call("GET", "/v1/terminal/readers/"+id, "", "")
	if !ok {
		return readerNow{}, "network_error"
	}
	if status != 200 {
		return readerNow{}, apiReason(status, body)
	}
	var r struct {
		Status   string          `json:"status"`
		Livemode *bool           `json:"livemode"`
		Location json.RawMessage `json:"location"`
		Action   *struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"action"`
	}
	if json.Unmarshal(body, &r) != nil {
		return readerNow{}, errStripe
	}
	if hostMode != "" && (r.Livemode == nil || !modeMatches(hostMode, *r.Livemode)) {
		return readerNow{}, declineReaderModeMismatch
	}
	out := readerNow{online: r.Status == "online", location: locationOf(r.Location), body: body}
	if r.Action != nil {
		out.actionType = r.Action.Type
		out.running = r.Action.Status == "" || r.Action.Status == "in_progress"
	}
	return out, ""
}

// displayAnswer: op "show" puts the cart on a smart reader's screen, op
// "clear" removes it with cancel_action (documented). Both refuse while a
// payment is in progress on the reader: neither may ever replace or cancel a
// customer's payment screen.
func displayAnswer(api stripeAPI, p eventPayload) []byte {
	if !validReaderID(p.ReaderID) {
		return hookFail(declineInvalidReader, nil)
	}
	var form string
	switch p.Op {
	case "show":
		f, ok := cartForm(p.Cart)
		if !ok {
			return hookFail("invalid_cart", nil)
		}
		form = f
	case "clear":
	default:
		return hookFail("invalid_op", nil)
	}
	rd, reason := readerView(api, p.ReaderID, p.HostMode)
	switch {
	case reason != "":
		return hookFail(reason, nil)
	case !rd.online:
		return hookFail("terminal_reader_offline", nil)
	case rd.busy():
		return hookFail("reader_busy", nil)
	}
	path := "/v1/terminal/readers/" + p.ReaderID + "/set_reader_display"
	if p.Op == "clear" {
		// cancel_action stops whatever is on the reader, a payment that starts
		// this moment too: send it only when a basket is showing.
		if !rd.running || rd.actionType != actionDisplay {
			return hookOK(nil)
		}
		path = "/v1/terminal/readers/" + p.ReaderID + "/cancel_action"
	}
	return posted(api.call("POST", path, form, ""))
}

// ---- disputes (read-back only) --------------------------------------------------

// disputesAnswer lists the disputes of one PaymentIntent (documented filter
// payment_intent). Nothing is stored; no dispute or charge id is returned.
// Needs a key with dispute read permission.
func disputesAnswer(api stripeAPI, p eventPayload) []byte {
	if !validPIRef(p.TransactionRef) {
		return hookFail("invalid_transaction_ref", nil)
	}
	body, status, ok := api.call("GET", "/v1/disputes?limit=10&payment_intent="+p.TransactionRef, "", "")
	if !ok {
		return hookFail("network_error", nil)
	}
	if status != 200 {
		return hookFail(apiReason(status, body), nil)
	}
	var resp struct {
		Data []struct {
			Amount   int64  `json:"amount"`
			Currency string `json:"currency"`
			Status   string `json:"status"`
			Reason   string `json:"reason"`
			Created  int64  `json:"created"`
			Evidence struct {
				DueBy   int64 `json:"due_by"`
				Has     bool  `json:"has_evidence"`
				PastDue bool  `json:"past_due"`
				Subs    int64 `json:"submission_count"`
			} `json:"evidence_details"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &resp) != nil {
		return hookFail(errStripe, nil)
	}
	rows := []map[string]any{}
	for _, d := range resp.Data {
		if len(rows) >= 10 {
			break
		}
		rows = append(rows, map[string]any{
			"amount": d.Amount, "currency": cleanASCII(d.Currency, 3), "status": cleanASCII(d.Status, 40),
			"reason": cleanASCII(d.Reason, 40), "created": d.Created, "due_by": d.Evidence.DueBy,
			"has_evidence": d.Evidence.Has, "past_due": d.Evidence.PastDue, "submission_count": d.Evidence.Subs,
		})
	}
	return hookOK(map[string]any{"disputes": rows})
}

// ---- routing ---------------------------------------------------------------------------

// Capability hook kinds: the last segment of the event type
// (payment.stripe.<kind>). The Tap to Pay entry has none of them: it holds no
// Stripe key.
const (
	hookReceipt  = "receipt"
	hookDisplay  = "display"
	hookDisputes = "disputes"
	hookTipping  = "tipping"
	hookCapture  = "capture"
	hookRelease  = "release"
	hookIncr     = "increment"
	hookInputs   = "inputs"

	captureManual = "manual"
)

// capHookKind returns the kind for payment.stripe.<kind> events, else "".
func capHookKind(evType string) string {
	const prefix = "payment.stripe."
	if !strings.HasPrefix(evType, prefix) {
		return ""
	}
	switch k := strings.TrimPrefix(evType, prefix); k {
	case hookReceipt, hookDisplay, hookDisputes, hookTipping, hookCapture, hookRelease, hookIncr, hookInputs:
		return k
	}
	return ""
}

// capHookRun dispatches one capability hook. tipPercents is the setting text,
// currency the tipping currency (already resolved against the shop).
func capHookRun(kind string, api stripeAPI, p eventPayload, tipPercents, currency string) []byte {
	switch kind {
	case hookReceipt:
		return receiptAnswer(api, p)
	case hookDisplay:
		return displayAnswer(api, p)
	case hookDisputes:
		return disputesAnswer(api, p)
	case hookTipping:
		return tippingAnswer(api, p, parseTipPercents(tipPercents), currency)
	case hookCapture:
		if p.Op == "status" {
			return holdStatusAnswer(api, p)
		}
		return captureAnswer(api, p)
	case hookRelease:
		return releaseAnswer(api, p)
	case hookIncr:
		return incrementAnswer(api, p)
	case hookInputs:
		return inputsAnswer(api, p)
	}
	return hookFail("invalid_op", nil)
}

// truthy reads a bool setting as the host stores it.
func truthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}
