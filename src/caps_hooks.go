package main

// Read/act hooks that need no core change and no plugin storage (card #8550
// slices of epic #8546). Each answers one JSON object on stdout, exit 0:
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
	"strconv"
	"strings"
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
		return hookOK(map[string]any{"sent": true})
	}
	body, status, ok := api.call("GET", "/v1/payment_intents/"+ref+"?expand[]=latest_charge", "", "")
	if !ok {
		return hookFail("network_error", nil)
	}
	if status != 200 {
		return hookFail(apiReason(status, body), nil)
	}
	var pi struct {
		Charge struct {
			Details struct {
				Card struct {
					Brand      string `json:"brand"`
					Last4      string `json:"last4"`
					ReadMethod string `json:"read_method"`
					Receipt    struct {
						AccountType string `json:"account_type"`
						AppName     string `json:"application_preferred_name"`
						AID         string `json:"dedicated_file_name"`
						ARC         string `json:"authorization_response_code"`
						Cryptogram  string `json:"application_cryptogram"`
						TVR         string `json:"terminal_verification_results"`
						TSI         string `json:"transaction_status_information"`
					} `json:"receipt"`
				} `json:"card_present"`
			} `json:"payment_method_details"`
		} `json:"latest_charge"`
	}
	// latest_charge is an id string when it was not expanded: unmarshal fails
	// for the struct, which is the "no details" answer.
	if json.Unmarshal(body, &pi) != nil {
		return hookFail("no_card_details", nil)
	}
	cp := pi.Charge.Details.Card
	r := cp.Receipt
	card := map[string]any{}
	put := func(k, v string, max int) {
		if c := cleanASCII(v, max); c != "" && c == strings.TrimSpace(v) {
			card[k] = c
		}
	}
	put("brand", cp.Brand, 24)
	put("read_method", cp.ReadMethod, 32)
	put("account_type", r.AccountType, 24)
	put("application_name", r.AppName, 32)
	put("aid", r.AID, 32)
	put("arc", r.ARC, 8)
	put("cryptogram", r.Cryptogram, 32)
	put("tvr", r.TVR, 16)
	put("tsi", r.TSI, 8)
	if len(cp.Last4) == 4 && strings.Trim(cp.Last4, "0123456789") == "" {
		card["last4"] = cp.Last4
	}
	if len(card) == 0 {
		return hookFail("no_card_details", nil)
	}
	return hookOK(map[string]any{"card": card})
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

// readerView is the part of a Terminal reader the display hook needs.
func readerView(api stripeAPI, id string) (online bool, busy bool, loc string, reason string) {
	body, status, ok := api.call("GET", "/v1/terminal/readers/"+id, "", "")
	if !ok {
		return false, false, "", "network_error"
	}
	if status != 200 {
		return false, false, "", apiReason(status, body)
	}
	var r struct {
		Status   string          `json:"status"`
		Location json.RawMessage `json:"location"`
		Action   *struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"action"`
	}
	if json.Unmarshal(body, &r) != nil {
		return false, false, "", errStripe
	}
	busy = r.Action != nil && r.Action.Type == "process_payment_intent" && r.Action.Status == "in_progress"
	return r.Status == "online", busy, locationOf(r.Location), ""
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
	online, busy, _, reason := readerView(api, p.ReaderID)
	switch {
	case reason != "":
		return hookFail(reason, nil)
	case !online:
		return hookFail("terminal_reader_offline", nil)
	case busy:
		return hookFail("reader_busy", nil)
	}
	path := "/v1/terminal/readers/" + p.ReaderID + "/set_reader_display"
	if p.Op == "clear" {
		path = "/v1/terminal/readers/" + p.ReaderID + "/cancel_action"
	}
	body, status, ok := api.call("POST", path, form, "")
	if !ok {
		return hookFail("network_error", nil)
	}
	if status != 200 {
		return hookFail(apiReason(status, body), nil)
	}
	return hookOK(nil)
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

// ---- on-reader tipping configuration -----------------------------------------------

// parseTipPercents reads "10,15,20" (comma separated whole numbers); anything
// that is not a list of integers yields nil.
func parseTipPercents(s string) []int {
	var out []int
	for _, f := range strings.Split(s, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil {
			return nil
		}
		out = append(out, n)
	}
	return out
}

// validTipPercents: exactly three distinct whole percentages 1..100 (Stripe's
// reader shows three suggestions).
func validTipPercents(p []int) bool {
	if len(p) != 3 {
		return false
	}
	seen := map[int]bool{}
	for _, n := range p {
		if n < 1 || n > 100 || seen[n] {
			return false
		}
		seen[n] = true
	}
	return true
}

func tipForm(cur string, pct []int) string {
	var parts []string
	for _, n := range pct {
		parts = append(parts, fmt.Sprintf("tipping[%s][percentages][]=%d", cur, n))
	}
	return strings.Join(parts, "&")
}

// locationConfig returns the reader's location id and the configuration
// assigned to it ("" = none), via GET reader and GET location.
func locationConfig(api stripeAPI, readerID string) (loc, cfg, reason string) {
	_, _, loc, reason = readerView(api, readerID)
	if reason != "" {
		return "", "", reason
	}
	if !locationIDRe.MatchString(loc) {
		return "", "", "no_location"
	}
	body, status, ok := api.call("GET", "/v1/terminal/locations/"+loc, "", "")
	if !ok {
		return "", "", "network_error"
	}
	if status != 200 {
		return "", "", apiReason(status, body)
	}
	var l struct {
		Override json.RawMessage `json:"configuration_overrides"`
	}
	if json.Unmarshal(body, &l) != nil {
		return "", "", errStripe
	}
	cfg = locationOf(l.Override) // an id string, or an expanded object
	if cfg != "" && !configIDRe.MatchString(cfg) {
		return "", "", errStripe
	}
	return loc, cfg, ""
}

// tippingAnswer: op "status" reads the tip percentages configured for the
// reader's location in one currency (read-only); op "apply" sets three tip
// percentages: it UPDATES the configuration already assigned to the location
// (so a splash screen or offline settings set there are untouched), and only
// when there is none creates one and assigns it. Changes reach readers within
// minutes (docs: up to 10). The account default configuration is never touched.
func tippingAnswer(api stripeAPI, p eventPayload, percents []int, currency string) []byte {
	cur := strings.ToLower(strings.TrimSpace(currency))
	if !validReaderID(p.ReaderID) {
		return hookFail(declineInvalidReader, nil)
	}
	if !currencyCodeRe.MatchString(cur) {
		return hookFail("currency_required", nil)
	}
	switch p.Op {
	case "status":
		_, cfg, reason := locationConfig(api, p.ReaderID)
		if reason != "" {
			return hookFail(reason, nil)
		}
		if cfg == "" {
			return hookOK(map[string]any{"configured": false, "scope": "location"})
		}
		body, status, ok := api.call("GET", "/v1/terminal/configurations/"+cfg, "", "")
		if !ok {
			return hookFail("network_error", nil)
		}
		if status != 200 {
			return hookFail(apiReason(status, body), nil)
		}
		var c struct {
			Tipping map[string]struct {
				Percentages []int `json:"percentages"`
			} `json:"tipping"`
		}
		_ = json.Unmarshal(body, &c)
		pc := c.Tipping[cur].Percentages
		if len(pc) == 0 {
			return hookOK(map[string]any{"configured": false, "scope": "location"})
		}
		return hookOK(map[string]any{"configured": true, "scope": "location", "percentages": pc})
	case "apply":
		if len(p.TipPercents) > 0 {
			percents = p.TipPercents
		}
		if !validTipPercents(percents) {
			return hookFail("invalid_tip_percents", nil)
		}
		loc, cfg, reason := locationConfig(api, p.ReaderID)
		if reason != "" {
			return hookFail(reason, nil)
		}
		form := tipForm(cur, percents)
		if cfg != "" {
			body, status, ok := api.call("POST", "/v1/terminal/configurations/"+cfg, form, "")
			if !ok {
				return hookFail("network_error", nil)
			}
			if status != 200 {
				return hookFail(apiReason(status, body), nil)
			}
			return hookOK(map[string]any{"created": false})
		}
		key := fmt.Sprintf("ut-tipcfg-%s-%s-%d-%d-%d", loc, cur, percents[0], percents[1], percents[2])
		body, status, ok := api.call("POST", "/v1/terminal/configurations", form, key)
		if !ok {
			return hookFail("network_error", nil)
		}
		var created struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(body, &created)
		if status != 200 || !configIDRe.MatchString(created.ID) {
			return hookFail(apiReason(status, body), nil)
		}
		body, status, ok = api.call("POST", "/v1/terminal/locations/"+loc, "configuration_overrides="+created.ID, "")
		if !ok {
			return hookFail("network_error", nil)
		}
		if status != 200 {
			return hookFail(apiReason(status, body), nil)
		}
		return hookOK(map[string]any{"created": true})
	}
	return hookFail("invalid_op", nil)
}

// ---- capture / release of a held authorisation -----------------------------------------

// captureAnswer captures (or, with release, cancels) a PaymentIntent held by
// manual capture. Amount > 0 captures that much (documented amount_to_capture,
// the rest of the hold is released). The real state is read back and reported;
// a hold is never cancelled by the capture hook, and release never touches a
// PaymentIntent that is not waiting for capture.
func captureAnswer(api stripeAPI, p eventPayload, release bool) []byte {
	ref := p.TransactionRef
	if !validPIRef(ref) {
		return hookFail("invalid_transaction_ref", nil)
	}
	if p.Amount < 0 {
		return hookFail("invalid_amount", nil)
	}
	read := func() (string, string) {
		body, status, ok := api.call("GET", "/v1/payment_intents/"+ref, "", "")
		if !ok {
			return "", "network_error"
		}
		if status != 200 {
			return "", apiReason(status, body)
		}
		var s struct {
			Status string `json:"status"`
		}
		_ = json.Unmarshal(body, &s)
		return cleanASCII(s.Status, 40), ""
	}
	if release {
		st, reason := read()
		if reason != "" {
			return hookFail(reason, nil)
		}
		if st != "requires_capture" {
			return hookFail("not_held", map[string]any{"status": st})
		}
		api.call("POST", "/v1/payment_intents/"+ref+"/cancel", "", "")
		st, reason = read()
		if reason != "" {
			return hookFail(reason, nil)
		}
		if st != "canceled" {
			return hookFail("outcome_unknown", map[string]any{"status": st})
		}
		return hookOK(map[string]any{"status": st})
	}
	form, key := "", "ut-cap-"+ref
	if p.Amount > 0 {
		form = fmt.Sprintf("amount_to_capture=%d", p.Amount)
		key = fmt.Sprintf("%s-%d", key, p.Amount)
	}
	api.call("POST", "/v1/payment_intents/"+ref+"/capture", form, key)
	st, reason := read()
	if reason != "" {
		return hookFail(reason, nil)
	}
	if st != "succeeded" {
		return hookFail(declineCaptureFailed, map[string]any{"status": st})
	}
	return hookOK(map[string]any{"status": st})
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

	captureManual = "manual"
	tipModeOff    = "off"
)

// capHookKind returns the kind for payment.stripe.<kind> events, else "".
func capHookKind(evType string) string {
	const prefix = "payment.stripe."
	if !strings.HasPrefix(evType, prefix) {
		return ""
	}
	switch k := strings.TrimPrefix(evType, prefix); k {
	case hookReceipt, hookDisplay, hookDisputes, hookTipping, hookCapture, hookRelease:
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
		return captureAnswer(api, p, false)
	case hookRelease:
		return captureAnswer(api, p, true)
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
