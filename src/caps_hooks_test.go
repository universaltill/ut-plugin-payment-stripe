package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func hookWorld(t *testing.T) (*capWire, stripeAPI) {
	t.Helper()
	w, srv := newCapWire(t)
	return w, httpStripe{srv.URL}
}

func answerMap(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("answer is not JSON: %s", b)
	}
	return m
}

// paid creates a PaymentIntent on the loopback and taps it.
func paidPI(t *testing.T, w *capWire, capture string) {
	t.Helper()
	w.pis["pi_9"] = &capPI{ID: "pi_9", Status: "requires_capture", Capture: capture, Currency: "gbp", Amount: 1250, Charge: "ch_pi_9"}
	if capture != "manual" {
		w.pis["pi_9"].Status = "succeeded"
	}
}

// ---- receipts ------------------------------------------------------------

func TestReceiptReadBackWhitelist(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "automatic")
	m := answerMap(t, receiptAnswer(api, eventPayload{TransactionRef: "pi_9"}))
	card, _ := m["card"].(map[string]any)
	if m["ok"] != true || card["aid"] != "A0000000031010" || card["application_name"] != "Stripe Credit" ||
		card["account_type"] != "credit" || card["last4"] != "4242" || card["brand"] != "visa" {
		t.Fatalf("answer %v", m)
	}
	req, _ := w.last("GET", "/v1/payment_intents/pi_9")
	if req.form.Get("expand[]") != "latest_charge" {
		t.Fatalf("must expand latest_charge: %v", req.form)
	}
	if _, leaked := m["charge"]; leaked || strings.Contains(string(receiptAnswer(api, eventPayload{TransactionRef: "pi_9"})), "ch_") {
		t.Fatal("the charge id must not be returned")
	}
}

func TestReceiptRefusesMalformedRefWithoutACall(t *testing.T) {
	w, api := hookWorld(t)
	for _, ref := range []string{"", "pi_9/../x", "ch_1", "pi_", "pi_9?x=1", "pi_9\n"} {
		m := answerMap(t, receiptAnswer(api, eventPayload{TransactionRef: ref}))
		if m["ok"] != false || m["error"] != "invalid_transaction_ref" {
			t.Errorf("%q -> %v", ref, m)
		}
	}
	if len(w.reqs) != 0 {
		t.Fatalf("no call may be made, got %d", len(w.reqs))
	}
}

func TestReceiptUnknownPaymentIntent(t *testing.T) {
	_, api := hookWorld(t)
	m := answerMap(t, receiptAnswer(api, eventPayload{TransactionRef: "pi_404"}))
	if m["ok"] != false || m["error"] != "not_found" {
		t.Fatalf("%v", m)
	}
}

func TestReceiptSendEmail(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "automatic")
	m := answerMap(t, receiptAnswer(api, eventPayload{Op: "send", TransactionRef: "pi_9", Email: "buyer@example.com"}))
	if m["ok"] != true || w.pis["pi_9"].Email != "buyer@example.com" {
		t.Fatalf("%v / %+v", m, w.pis["pi_9"])
	}
	if strings.Contains(string(receiptAnswer(api, eventPayload{Op: "send", TransactionRef: "pi_9", Email: "buyer@example.com"})), "buyer@") {
		t.Fatal("the address must not be echoed")
	}
	bad := answerMap(t, receiptAnswer(api, eventPayload{Op: "send", TransactionRef: "pi_9", Email: "nope"}))
	if bad["ok"] != false || bad["error"] != "invalid_email" {
		t.Fatalf("%v", bad)
	}
}

// ---- reader display --------------------------------------------------------

func cart(lines ...cartLine) *cartIn {
	return &cartIn{Currency: "gbp", Lines: lines, Tax: 100, Total: 0}
}

func TestDisplayShowsCart(t *testing.T) {
	w, api := hookWorld(t)
	c := &cartIn{Currency: "GBP", Tax: 100, Total: 1998, Lines: []cartLine{{Description: "Caramel latte", Amount: 659}, {Description: "Donut", Quantity: 3, Amount: 1239}}}
	m := answerMap(t, displayAnswer(api, eventPayload{Op: "show", ReaderID: "tmr_1", Cart: c}))
	if m["ok"] != true {
		t.Fatalf("%v", m)
	}
	req, _ := w.last("POST", "/set_reader_display")
	f := req.form
	if f.Get("type") != "cart" || f.Get("cart[currency]") != "gbp" || f.Get("cart[tax]") != "100" || f.Get("cart[total]") != "1998" ||
		f.Get("cart[line_items][0][description]") != "Caramel latte" || f.Get("cart[line_items][0][amount]") != "659" || f.Get("cart[line_items][0][quantity]") != "1" ||
		f.Get("cart[line_items][1][description]") != "3 x Donut" || f.Get("cart[line_items][1][amount]") != "1239" || f.Get("cart[line_items][1][quantity]") != "1" {
		t.Fatalf("form %v", f)
	}
}

func TestDisplayRefusesCartThatDoesNotAddUp(t *testing.T) {
	w, api := hookWorld(t)
	cases := map[string]*cartIn{
		"total":    {Currency: "gbp", Tax: 0, Total: 5, Lines: []cartLine{{Description: "a", Amount: 10}}},
		"negative": {Currency: "gbp", Total: 5, Lines: []cartLine{{Description: "a", Amount: 10}, {Description: "disc", Amount: -5}}},
		"currency": {Currency: "pounds", Total: 10, Lines: []cartLine{{Description: "a", Amount: 10}}},
		"empty":    {Currency: "gbp", Total: 0},
		"nodesc":   {Currency: "gbp", Total: 10, Lines: []cartLine{{Description: "  ", Amount: 10}}},
		"qty":      {Currency: "gbp", Total: 10, Lines: []cartLine{{Description: "a", Quantity: -2, Amount: 10}}},
	}
	for name, c := range cases {
		m := answerMap(t, displayAnswer(api, eventPayload{Op: "show", ReaderID: "tmr_1", Cart: c}))
		if m["ok"] != false || m["error"] != "invalid_cart" {
			t.Errorf("%s -> %v", name, m)
		}
	}
	if len(w.reqs) != 0 {
		t.Fatalf("an invalid cart must make no call, got %d", len(w.reqs))
	}
	if m := answerMap(t, displayAnswer(api, eventPayload{Op: "show", ReaderID: "x/../y", Cart: &cartIn{Currency: "gbp", Total: 10, Lines: []cartLine{{Description: "a", Amount: 10}}}})); m["error"] != "invalid_reader" {
		t.Fatalf("%v", m)
	}
}

func TestDisplayCapsLinesAndCleansDescriptions(t *testing.T) {
	w, api := hookWorld(t)
	var lines []cartLine
	for i := 0; i < maxCartLines+1; i++ {
		lines = append(lines, cartLine{Description: "x", Amount: 1})
	}
	m := answerMap(t, displayAnswer(api, eventPayload{Op: "show", ReaderID: "tmr_1", Cart: &cartIn{Currency: "gbp", Total: int64(len(lines)), Lines: lines}}))
	if m["error"] != "invalid_cart" {
		t.Fatalf("too many lines: %v", m)
	}
	long := strings.Repeat("é", 300) + "\x07ok"
	answerMap(t, displayAnswer(api, eventPayload{Op: "show", ReaderID: "tmr_1", Cart: &cartIn{Currency: "gbp", Total: 10, Lines: []cartLine{{Description: long, Amount: 10}}}}))
	req, _ := w.last("POST", "/set_reader_display")
	d := req.form.Get("cart[line_items][0][description]")
	if len([]rune(d)) > maxDescRunes || strings.ContainsRune(d, 7) {
		t.Fatalf("description %q", d)
	}
}

func TestDisplayClearNeverCancelsAPayment(t *testing.T) {
	w, api := hookWorld(t)
	w.readers["tmr_1"].Action = map[string]any{"type": "process_payment_intent", "status": "in_progress"}
	m := answerMap(t, displayAnswer(api, eventPayload{Op: "clear", ReaderID: "tmr_1"}))
	if m["ok"] != false || m["error"] != "reader_busy" {
		t.Fatalf("%v", m)
	}
	if w.count("POST", "/cancel_action") != 0 {
		t.Fatal("cancel_action would have cancelled a payment in flight")
	}
	w.readers["tmr_1"].Action = map[string]any{"type": "set_reader_display", "status": "in_progress"}
	m = answerMap(t, displayAnswer(api, eventPayload{Op: "clear", ReaderID: "tmr_1"}))
	if m["ok"] != true || w.count("POST", "/cancel_action") != 1 {
		t.Fatalf("%v", m)
	}
}

func TestDisplayReaderOffline(t *testing.T) {
	w, api := hookWorld(t)
	w.readers["tmr_1"].Status = "offline"
	m := answerMap(t, displayAnswer(api, eventPayload{Op: "show", ReaderID: "tmr_1", Cart: &cartIn{Currency: "gbp", Total: 10, Lines: []cartLine{{Description: "a", Amount: 10}}}}))
	if m["ok"] != false || m["error"] != "terminal_reader_offline" {
		t.Fatalf("%v", m)
	}
}

// ---- disputes ------------------------------------------------------------------

func TestDisputesReadBack(t *testing.T) {
	w, api := hookWorld(t)
	w.dispute = []map[string]any{
		{"id": "du_1", "payment_intent": "pi_9", "charge": "ch_1", "amount": 1250, "currency": "gbp", "reason": "fraudulent",
			"status": "needs_response", "created": 1700000000,
			"evidence_details": map[string]any{"due_by": 1701000000, "has_evidence": false, "past_due": false, "submission_count": 0}},
		{"id": "du_2", "payment_intent": "pi_other", "amount": 5},
	}
	out := disputesAnswer(api, eventPayload{TransactionRef: "pi_9"})
	m := answerMap(t, out)
	ds, _ := m["disputes"].([]any)
	if m["ok"] != true || len(ds) != 1 {
		t.Fatalf("%s", out)
	}
	d := ds[0].(map[string]any)
	if d["status"] != "needs_response" || d["reason"] != "fraudulent" || d["due_by"] != float64(1701000000) || d["amount"] != float64(1250) {
		t.Fatalf("%v", d)
	}
	if strings.Contains(string(out), "du_") || strings.Contains(string(out), "ch_") {
		t.Fatalf("no provider ids in the answer: %s", out)
	}
	req, _ := w.last("GET", "/v1/disputes")
	if req.form.Get("payment_intent") != "pi_9" {
		t.Fatalf("form %v", req.form)
	}
}

func TestDisputesNoneAndForbidden(t *testing.T) {
	_, api := hookWorld(t)
	m := answerMap(t, disputesAnswer(api, eventPayload{TransactionRef: "pi_9"}))
	if ds, _ := m["disputes"].([]any); m["ok"] != true || len(ds) != 0 {
		t.Fatalf("%v", m)
	}
	if m := answerMap(t, disputesAnswer(api, eventPayload{TransactionRef: "bad"})); m["error"] != "invalid_transaction_ref" {
		t.Fatalf("%v", m)
	}
	denied := &statusAPI{code: http.StatusForbidden}
	if m := answerMap(t, disputesAnswer(denied, eventPayload{TransactionRef: "pi_9"})); m["error"] != "key_lacks_permission" {
		t.Fatalf("%v", m)
	}
}

// statusAPI answers every call with one HTTP status and a body with a message
// that must never be repeated.
type statusAPI struct{ code int }

func (s *statusAPI) call(method, path, form, idem string) ([]byte, int, bool) {
	return []byte(`{"error":{"message":"sk_test_leak"}}`), s.code, true
}

// ---- tipping configuration --------------------------------------------------

func TestTippingApplyCreatesAndAssignsAConfiguration(t *testing.T) {
	w, api := hookWorld(t)
	m := answerMap(t, tippingAnswer(api, eventPayload{Op: "apply", ReaderID: "tmr_1"}, []int{10, 15, 20}, "gbp"))
	if m["ok"] != true {
		t.Fatalf("%v", m)
	}
	var cfg string
	for id, f := range w.cfgs {
		cfg = id
		if got := f["tipping[gbp][percentages][]"]; strings.Join(got, ",") != "10,15,20" {
			t.Fatalf("percentages %v", got)
		}
	}
	if cfg == "" || w.locs["tml_1"] != cfg {
		t.Fatalf("configuration %q not assigned to the reader's location: %v", cfg, w.locs)
	}
	req, _ := w.last("POST", "/v1/terminal/configurations")
	if req.idem == "" {
		t.Fatal("create must carry an Idempotency-Key")
	}
}

func TestTippingApplyUpdatesAnExistingOverrideInsteadOfReplacingIt(t *testing.T) {
	w, api := hookWorld(t)
	w.cfgs["tmc_77"] = nil
	w.locs["tml_1"] = "tmc_77"
	m := answerMap(t, tippingAnswer(api, eventPayload{Op: "apply", ReaderID: "tmr_1"}, []int{5, 10, 15}, "gbp"))
	if m["ok"] != true {
		t.Fatalf("%v", m)
	}
	if len(w.cfgs) != 1 || strings.Join(w.cfgs["tmc_77"]["tipping[gbp][percentages][]"], ",") != "5,10,15" {
		t.Fatalf("existing configuration must be updated in place: %v", w.cfgs)
	}
	if w.locs["tml_1"] != "tmc_77" || w.count("POST", "/v1/terminal/locations/tml_1") != 0 {
		t.Fatal("the location's assignment must not change")
	}
}

func TestTippingApplyValidatesBeforeAnyCall(t *testing.T) {
	w, api := hookWorld(t)
	cases := []struct {
		pct []int
		cur string
		rd  string
	}{
		{[]int{10, 15}, "gbp", "tmr_1"},          // not three
		{[]int{10, 15, 15}, "gbp", "tmr_1"},      // duplicate
		{[]int{0, 10, 15}, "gbp", "tmr_1"},       // zero
		{[]int{10, 15, 101}, "gbp", "tmr_1"},     // over 100
		{[]int{10, 15, 20}, "pounds", "tmr_1"},   // currency
		{[]int{10, 15, 20}, "", "tmr_1"},         // no currency
		{[]int{10, 15, 20}, "gbp", "tmr_1/../x"}, // reader
	}
	for _, c := range cases {
		m := answerMap(t, tippingAnswer(api, eventPayload{Op: "apply", ReaderID: c.rd}, c.pct, c.cur))
		if m["ok"] != false {
			t.Errorf("%+v -> %v", c, m)
		}
	}
	if len(w.reqs) != 0 {
		t.Fatalf("no call may be made, got %d", len(w.reqs))
	}
}

func TestTippingStatus(t *testing.T) {
	w, api := hookWorld(t)
	m := answerMap(t, tippingAnswer(api, eventPayload{Op: "status", ReaderID: "tmr_1"}, nil, "gbp"))
	if m["ok"] != true || m["configured"] != false {
		t.Fatalf("%v", m)
	}
	w.cfgs["tmc_5"] = map[string][]string{"tipping[gbp][percentages][]": {"10", "15", "20"}}
	w.locs["tml_1"] = "tmc_5"
	m = answerMap(t, tippingAnswer(api, eventPayload{Op: "status", ReaderID: "tmr_1"}, nil, "gbp"))
	pc, _ := m["percentages"].([]any)
	if m["configured"] != true || len(pc) != 3 {
		t.Fatalf("%v", m)
	}
	if w.count("POST", "") != 0 {
		t.Fatal("status is read-only")
	}
}

func TestParseTipPercents(t *testing.T) {
	cases := map[string][]int{"10,15,20": {10, 15, 20}, " 5 , 10 ,15": {5, 10, 15}, "10;15;20": nil, "10,15": {10, 15}, "a,b": nil, "": nil}
	for in, want := range cases {
		got := parseTipPercents(in)
		if len(got) != len(want) {
			t.Errorf("%q -> %v want %v", in, got, want)
			continue
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("%q -> %v want %v", in, got, want)
			}
		}
	}
}

// ---- capture / release of a held authorisation ---------------------------------

func TestCaptureHookFullAndPartial(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "manual")
	m := answerMap(t, captureAnswer(api, eventPayload{TransactionRef: "pi_9", Amount: 1000}, false))
	if m["ok"] != true || m["status"] != "succeeded" {
		t.Fatalf("%v", m)
	}
	req, _ := w.last("POST", "/capture")
	if req.form.Get("amount_to_capture") != "1000" || req.idem != "ut-cap-pi_9-1000" {
		t.Fatalf("%v idem=%s", req.form, req.idem)
	}
	paidPI(t, w, "manual")
	captureAnswer(api, eventPayload{TransactionRef: "pi_9"}, false)
	req, _ = w.last("POST", "/capture")
	if req.form.Get("amount_to_capture") != "" || req.idem != "ut-cap-pi_9" {
		t.Fatalf("full capture sends no amount: %v idem=%s", req.form, req.idem)
	}
}

func TestCaptureHookRefusesNegativeAmountAndBadRef(t *testing.T) {
	w, api := hookWorld(t)
	if m := answerMap(t, captureAnswer(api, eventPayload{TransactionRef: "pi_9", Amount: -1}, false)); m["error"] != "invalid_amount" {
		t.Fatalf("%v", m)
	}
	if m := answerMap(t, captureAnswer(api, eventPayload{TransactionRef: "x"}, false)); m["error"] != "invalid_transaction_ref" {
		t.Fatalf("%v", m)
	}
	if len(w.reqs) != 0 {
		t.Fatalf("calls made: %d", len(w.reqs))
	}
}

func TestCaptureHookFailedCaptureIsReportedAsItIs(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "manual")
	w.failCapture = true
	m := answerMap(t, captureAnswer(api, eventPayload{TransactionRef: "pi_9"}, false))
	if m["ok"] != false || m["status"] != "requires_capture" {
		t.Fatalf("a failed capture must show the real state: %v", m)
	}
	if w.pis["pi_9"].Status != "requires_capture" {
		t.Fatal("the hold must not be cancelled by a capture hook")
	}
}

func TestReleaseHookCancelsAHold(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "manual")
	m := answerMap(t, captureAnswer(api, eventPayload{TransactionRef: "pi_9"}, true))
	if m["ok"] != true || m["status"] != "canceled" || w.pis["pi_9"].Status != "canceled" {
		t.Fatalf("%v", m)
	}
}

func TestReleaseHookNeverTouchesACapturedPayment(t *testing.T) {
	w, api := hookWorld(t)
	paidPI(t, w, "automatic") // succeeded
	m := answerMap(t, captureAnswer(api, eventPayload{TransactionRef: "pi_9"}, true))
	if m["ok"] != false || m["status"] != "succeeded" {
		t.Fatalf("%v", m)
	}
	if w.count("POST", "/cancel") != 0 {
		t.Fatal("release must check the state first and never cancel a captured payment")
	}
}
