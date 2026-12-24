package main

// capWire: a loopback Stripe built from the DOCUMENTED server-driven Terminal
// API (docs.stripe.com, read 2026-12-17) for the capability tests: manual
// capture, on-reader tipping, receipts, reader display, disputes, Terminal
// configurations. It is NOT a recording of Stripe and nothing here talks to
// Stripe. It only keeps the behaviour the docs state; where the docs are
// silent the plugin's tests do not rely on it.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type capPI struct {
	ID, Status, Capture, Currency, Email string
	Amount, Tip                          int64
	Charge                               string
	Canceled                             bool
	Received                             int64 // amount_received after capture
	Created, CaptureBefore               int64 // charge.created, card_present.capture_before (0 = null)
	Incremental                          bool  // incremental_authorization_supported
	Live                                 bool
}

type capReader struct {
	Status     string // online | offline
	Livemode   bool
	Location   string
	Action     map[string]any
	ProcessCfg url.Values // the last process_payment_intent form
}

type capWire struct {
	mu sync.Mutex

	pis     map[string]*capPI
	readers map[string]*capReader
	cfgs    map[string]url.Values // tmc_ -> create/update form
	locs    map[string]string     // tml_ -> configuration_overrides
	dispute []map[string]any
	reqs    []wireReq

	n             int
	tipEnabled    bool  // a Configuration with tipping reaches the reader (not modelled by hierarchy)
	tipPicked     int64 // what the customer picks on the reader
	cancelOnTap   bool  // the customer presses the reader's cancel button
	failCapture   bool  // capture answers an api_error
	failCancel    bool  // PaymentIntent cancel answers an api_error
	keepOldTips   bool
	noReceipt     bool   // the charge carries no EMV receipt block
	refuseRel     bool   // cancel answers a definite 4xx and changes nothing
	capFails      []int  // HTTP statuses the next captures answer with, nothing captured
	expired       string // capture answers this expiry code; the hold still reads requires_capture
	noTap         bool   // nobody presents a card
	procFail      int    // process_payment_intent shows the prompt but answers this status
	refuseCap     bool   // capture answers a definite 4xx and changes nothing
	captureAnyway bool   // single-message card: captured at once in spite of capture_method=manual
	declineIncr   bool   // increment_authorization answers card_declined
}

func newCapWire(t *testing.T) (*capWire, *httptest.Server) {
	t.Helper()
	w := &capWire{
		pis:     map[string]*capPI{},
		readers: map[string]*capReader{"tmr_1": {Status: "online", Location: "tml_1"}},
		cfgs:    map[string]url.Values{},
		locs:    map[string]string{"tml_1": ""},
	}
	srv := httptest.NewServer(http.HandlerFunc(w.handler))
	t.Cleanup(srv.Close)
	return w, srv
}

func (w *capWire) count(method, suffix string) int {
	n := 0
	for _, r := range w.reqs {
		if r.method == method && strings.HasSuffix(r.path, suffix) {
			n++
		}
	}
	return n
}

func (w *capWire) last(method, suffix string) (wireReq, bool) {
	for i := len(w.reqs) - 1; i >= 0; i-- {
		if w.reqs[i].method == method && strings.HasSuffix(w.reqs[i].path, suffix) {
			return w.reqs[i], true
		}
	}
	return wireReq{}, false
}

func (w *capWire) piJSON(p *capPI, expand bool) map[string]any {
	m := map[string]any{"id": p.ID, "object": "payment_intent", "status": p.Status, "amount": p.Amount,
		"currency": p.Currency, "capture_method": p.Capture, "livemode": p.Live, "amount_received": p.Received, "amount_details": map[string]any{"tip": map[string]any{}}}
	if p.Tip > 0 || (p.Status == "succeeded" || p.Status == "requires_capture") && w.tipEnabled {
		m["amount_details"] = map[string]any{"tip": map[string]any{"amount": p.Tip}}
	}
	m["amount_capturable"] = 0
	if p.Status == "requires_capture" {
		m["amount_capturable"] = p.Amount
	}
	if p.Email != "" {
		m["receipt_email"] = p.Email
	}
	if p.Charge != "" {
		if expand {
			var before any
			if p.CaptureBefore > 0 {
				before = p.CaptureBefore
			}
			if w.noReceipt {
				m["latest_charge"] = map[string]any{"id": p.Charge, "created": p.Created}
				return m
			}
			m["latest_charge"] = map[string]any{"id": p.Charge, "created": p.Created, "payment_method_details": map[string]any{"card_present": map[string]any{
				"capture_before": before, "incremental_authorization_supported": p.Incremental,
				"brand": "visa", "last4": "4242", "read_method": "contactless_emv",
				"receipt": map[string]any{"account_type": "credit", "application_preferred_name": "Stripe Credit",
					"dedicated_file_name": "A0000000031010", "authorization_response_code": "00",
					"application_cryptogram": "AB12CD34", "terminal_verification_results": "0000000000", "transaction_status_information": "0000",
					"cardholder_verification_method": "none", "authorization_code": "A1B2C3"}}}}
		} else {
			m["latest_charge"] = p.Charge
		}
	}
	return m
}

func (w *capWire) handler(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	raw, _ := io.ReadAll(r.Body)
	form, _ := url.ParseQuery(string(raw))
	q := r.URL.Query()
	for k, v := range q {
		if _, ok := form[k]; !ok {
			form[k] = v
		}
	}
	w.reqs = append(w.reqs, wireReq{method: r.Method, path: r.URL.Path, form: form, idem: r.Header.Get("Idempotency-Key")})
	send := func(code int, v any) {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(code)
		_ = json.NewEncoder(rw).Encode(v)
	}
	apiErr := func(code int, ecode string) {
		send(code, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": ecode, "message": "secret sk_test_leak"}})
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/") // v1 ...
	p := r.URL.Path
	switch {
	case r.Method == "POST" && p == "/v1/payment_intents":
		w.n++
		id := fmt.Sprintf("pi_%d", w.n)
		amt, _ := strconv.ParseInt(form.Get("amount"), 10, 64)
		pi := &capPI{ID: id, Status: "requires_payment_method", Capture: form.Get("capture_method"), Currency: form.Get("currency"), Amount: amt, Email: form.Get("receipt_email")}
		if pi.Capture == "" {
			pi.Capture = "automatic"
		}
		w.pis[id] = pi
		send(200, w.piJSON(pi, false))
	case len(parts) == 3 && parts[1] == "payment_intents" && r.Method == "GET":
		pi := w.pis[parts[2]]
		if pi == nil {
			apiErr(404, "resource_missing")
			return
		}
		send(200, w.piJSON(pi, form.Get("expand[]") == "latest_charge"))
	case len(parts) == 3 && parts[1] == "payment_intents" && r.Method == "POST":
		pi := w.pis[parts[2]]
		if pi == nil {
			apiErr(404, "resource_missing")
			return
		}
		if e := form.Get("receipt_email"); e != "" {
			pi.Email = e
		}
		send(200, w.piJSON(pi, false))
	case len(parts) == 4 && parts[1] == "payment_intents" && parts[3] == "capture":
		pi := w.pis[parts[2]]
		if len(w.capFails) > 0 {
			st := w.capFails[0]
			w.capFails = w.capFails[1:]
			apiErr(st, "try_again")
			return
		}
		if w.expired != "" {
			apiErr(400, w.expired)
			return
		}
		if w.refuseCap {
			apiErr(400, "amount_too_small")
			return
		}
		if pi == nil || w.failCapture {
			send(500, map[string]any{"error": map[string]any{"type": "api_error"}})
			return
		}
		if pi.Status != "requires_capture" {
			apiErr(400, "payment_intent_unexpected_state")
			return
		}
		if a := form.Get("amount_to_capture"); a != "" {
			n, _ := strconv.ParseInt(a, 10, 64)
			if n > pi.Amount {
				apiErr(400, "amount_too_large")
				return
			}
			pi.Received = n
		} else {
			pi.Received = pi.Amount
		}
		pi.Status = "succeeded"
		send(200, w.piJSON(pi, false))
	case len(parts) == 4 && parts[1] == "payment_intents" && parts[3] == "increment_authorization":
		// docs.stripe.com/api/payment_intents/increment_authorization
		pi := w.pis[parts[2]]
		n, _ := strconv.ParseInt(form.Get("amount"), 10, 64)
		switch {
		case pi == nil:
			apiErr(404, "resource_missing")
		case pi.Status != "requires_capture" || !pi.Incremental || n <= pi.Amount:
			apiErr(400, "payment_intent_unexpected_state")
		case w.declineIncr:
			apiErr(402, "card_declined")
		default:
			pi.Amount = n
			send(200, w.piJSON(pi, false))
		}
	case len(parts) == 4 && parts[1] == "payment_intents" && parts[3] == "cancel":
		if w.refuseRel {
			apiErr(400, "payment_intent_unexpected_state")
			return
		}
		pi := w.pis[parts[2]]
		if pi == nil || w.failCancel {
			send(500, map[string]any{"error": map[string]any{"type": "api_error"}})
			return
		}
		if pi.Status == "succeeded" || pi.Status == "canceled" {
			apiErr(400, "payment_intent_unexpected_state")
			return
		}
		pi.Status = "canceled"
		send(200, w.piJSON(pi, false))
	case len(parts) == 4 && parts[1] == "terminal" && parts[2] == "readers" && r.Method == "GET":
		rd := w.readers[parts[3]]
		if rd == nil {
			apiErr(404, "resource_missing")
			return
		}
		send(200, w.readerJSON(parts[3], rd))
	case len(parts) == 5 && parts[1] == "terminal" && parts[2] == "readers" && r.Method == "POST":
		w.readerAction(parts[3], parts[4], form, send, apiErr)
	case len(parts) == 6 && parts[1] == "test_helpers" && parts[5] == "present_payment_method":
		w.present(parts[4], send, apiErr)
	case len(parts) == 4 && parts[1] == "terminal" && parts[2] == "locations" && r.Method == "GET":
		c, ok := w.locs[parts[3]]
		if !ok {
			apiErr(404, "resource_missing")
			return
		}
		m := map[string]any{"id": parts[3], "object": "terminal.location"}
		if c != "" {
			m["configuration_overrides"] = c
		}
		send(200, m)
	case len(parts) == 4 && parts[1] == "terminal" && parts[2] == "locations" && r.Method == "POST":
		if _, ok := w.locs[parts[3]]; !ok {
			apiErr(404, "resource_missing")
			return
		}
		w.locs[parts[3]] = form.Get("configuration_overrides")
		send(200, map[string]any{"id": parts[3], "configuration_overrides": w.locs[parts[3]]})
	case p == "/v1/terminal/configurations" && r.Method == "GET":
		// docs: "retrieve the account default configuration", is_account_default=true
		data := []any{}
		if f, ok := w.cfgs["tmc_default"]; ok && form.Get("is_account_default") == "true" {
			data = append(data, w.cfgJSON("tmc_default", f))
		}
		send(200, map[string]any{"object": "list", "data": data})
	case p == "/v1/terminal/configurations" && r.Method == "POST":
		w.n++
		id := fmt.Sprintf("tmc_%d", w.n)
		w.cfgs[id] = form
		send(200, w.cfgJSON(id, form))
	case len(parts) == 4 && parts[1] == "terminal" && parts[2] == "configurations" && r.Method == "POST":
		if _, ok := w.cfgs[parts[3]]; !ok {
			apiErr(404, "resource_missing")
			return
		}
		if w.keepOldTips { // a Configuration update that did not take
			send(200, w.cfgJSON(parts[3], w.cfgs[parts[3]]))
			return
		}
		w.cfgs[parts[3]] = form
		send(200, w.cfgJSON(parts[3], form))
	case len(parts) == 4 && parts[1] == "terminal" && parts[2] == "configurations" && r.Method == "GET":
		f, ok := w.cfgs[parts[3]]
		if !ok {
			apiErr(404, "resource_missing")
			return
		}
		send(200, w.cfgJSON(parts[3], f))
	case p == "/v1/refunds" && r.Method == "GET":
		send(200, map[string]any{"object": "list", "data": []any{}})
	case p == "/v1/refunds" && r.Method == "POST":
		pi := w.pis[form.Get("payment_intent")]
		if pi == nil || pi.Status != "succeeded" {
			apiErr(400, "payment_intent_unexpected_state")
			return
		}
		send(200, map[string]any{"id": "re_1", "status": "succeeded"})
	case p == "/v1/disputes" && r.Method == "GET":
		var out []map[string]any
		for _, d := range w.dispute {
			if want := form.Get("payment_intent"); want != "" && d["payment_intent"] != want {
				continue
			}
			out = append(out, d)
		}
		send(200, map[string]any{"object": "list", "data": out})
	default:
		apiErr(404, "unexpected_call")
	}
}

// cfgJSON renders a Configuration from the form it was written with.
func (w *capWire) cfgJSON(id string, f url.Values) map[string]any {
	ints := func(vals []string) []int {
		var out []int
		for _, s := range vals {
			n, _ := strconv.Atoi(s)
			out = append(out, n)
		}
		return out
	}
	tip := map[string]any{}
	for _, cur := range []string{"gbp", "eur", "usd"} {
		c := map[string]any{}
		if v := f["tipping["+cur+"][percentages][]"]; len(v) > 0 {
			c["percentages"] = ints(v)
		}
		if v := f["tipping["+cur+"][fixed_amounts][]"]; len(v) > 0 {
			c["fixed_amounts"] = ints(v)
		}
		if v := f["tipping["+cur+"][smart_tip_threshold]"]; len(v) > 0 {
			c["smart_tip_threshold"] = ints(v)[0]
		}
		if len(c) > 0 {
			tip[cur] = c
		}
	}
	return map[string]any{"id": id, "object": "terminal.configuration", "tipping": tip}
}

func (w *capWire) readerJSON(id string, rd *capReader) map[string]any {
	m := map[string]any{"id": id, "object": "terminal.reader", "status": rd.Status, "livemode": rd.Livemode, "location": rd.Location}
	if rd.Action != nil {
		m["action"] = rd.Action
	}
	return m
}

func (w *capWire) readerAction(id, op string, form url.Values, send func(int, any), apiErr func(int, string)) {
	rd := w.readers[id]
	if rd == nil {
		apiErr(404, "resource_missing")
		return
	}
	if rd.Status != "online" {
		apiErr(400, "terminal_reader_offline")
		return
	}
	busy := rd.Action != nil && rd.Action["status"] == "in_progress" && rd.Action["type"] == "process_payment_intent"
	switch op {
	case "process_payment_intent":
		if busy {
			apiErr(400, "terminal_reader_busy")
			return
		}
		pi := w.pis[form.Get("payment_intent")]
		if pi == nil || pi.Status != "requires_payment_method" {
			apiErr(400, "intent_invalid_state")
			return
		}
		rd.ProcessCfg = form
		rd.Action = map[string]any{"type": "process_payment_intent", "status": "in_progress",
			"process_payment_intent": map[string]any{"payment_intent": pi.ID}}
		if w.procFail != 0 {
			apiErr(w.procFail, "api_error")
			return
		}
		send(200, w.readerJSON(id, rd))
	case "set_reader_display":
		if busy {
			apiErr(400, "terminal_reader_busy")
			return
		}
		if form.Get("type") != "cart" {
			apiErr(400, "parameter_invalid_enum")
			return
		}
		rd.Action = map[string]any{"type": "set_reader_display", "status": "in_progress"}
		send(200, w.readerJSON(id, rd))
	case "collect_inputs":
		// docs.stripe.com/api/terminal/readers/collect_inputs
		if busy {
			apiErr(400, "terminal_reader_busy")
			return
		}
		rd.ProcessCfg = form
		var ins []any
		for i := 0; form.Get(fmt.Sprintf("inputs[%d][type]", i)) != ""; i++ {
			typ := form.Get(fmt.Sprintf("inputs[%d][type]", i))
			ins = append(ins, map[string]any{"type": typ, "skipped": false, typ: map[string]any{"value": nil}})
		}
		rd.Action = map[string]any{"type": "collect_inputs", "status": "in_progress",
			"collect_inputs": map[string]any{"inputs": ins, "metadata": map[string]any{"ut_request_id": form.Get("metadata[ut_request_id]")}}}
		send(200, w.readerJSON(id, rd))
	case "cancel_action":
		if busy && rd.ProcessCfg.Get("authorizing") == "1" {
			apiErr(400, "terminal_reader_busy")
			return
		}
		rd.Action = nil
		send(200, w.readerJSON(id, rd))
	default:
		apiErr(404, "unexpected_call")
	}
}

// present simulates the simulated reader's tap (test helper, documented).
func (w *capWire) present(id string, send func(int, any), apiErr func(int, string)) {
	if w.noTap {
		send(200, map[string]any{})
		return
	}
	rd := w.readers[id]
	if rd == nil || rd.Action == nil || rd.Action["type"] != "process_payment_intent" {
		apiErr(400, "terminal_reader_invalid_state")
		return
	}
	pi := w.pis[rd.Action["process_payment_intent"].(map[string]any)["payment_intent"].(string)]
	if w.cancelOnTap && rd.ProcessCfg.Get("process_config[enable_customer_cancellation]") == "true" {
		rd.Action["status"], rd.Action["failure_code"] = "failed", "customer_canceled"
		send(200, w.readerJSON(id, rd))
		return
	}
	if w.tipEnabled && rd.ProcessCfg.Get("process_config[skip_tipping]") != "true" {
		pi.Tip = w.tipPicked
		pi.Amount += pi.Tip
	}
	pi.Charge = "ch_" + pi.ID
	pi.Status = "succeeded"
	pi.Created = 1_700_000_000
	if pi.Capture == "manual" && !w.captureAnyway {
		pi.Status = "requires_capture"
	} else {
		pi.Received = pi.Amount
	}
	rd.Action["status"] = "succeeded"
	send(200, w.readerJSON(id, rd))
}

// lossyAPI performs every call but loses the answer of a POST whose path ends
// with suffix, the way a dropped connection does: Stripe may have acted.
type lossyAPI struct {
	inner  stripeAPI
	suffix string
	drop   bool // the request itself never reached Stripe
}

func (l lossyAPI) call(method, path, form, idemKey string) ([]byte, int, bool) {
	if method == "POST" && strings.HasSuffix(path, l.suffix) {
		if !l.drop {
			l.inner.call(method, path, form, idemKey)
		}
		return nil, 0, false
	}
	return l.inner.call(method, path, form, idemKey)
}

// capWorld builds a charger on the loopback with a fake clock.
func capWorld(t *testing.T, mut func(c *terminalCharger)) (*capWire, *terminalCharger) {
	t.Helper()
	w, srv := newCapWire(t)
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	c := &terminalCharger{api: httpStripe{srv.URL}, clk: clk, kv: memKV{}, sk: "sk_test_x", currency: "gbp",
		readerID: "tmr_1", requestID: "evt-1", amount: 1250, start: clk.t}
	if mut != nil {
		mut(c)
	}
	return w, c
}
