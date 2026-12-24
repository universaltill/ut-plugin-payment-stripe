package main

import (
	"strings"
	"testing"
)

// Questions on the reader (ut-docs#8566, collect_inputs) and the shared "is the
// reader free" rule (ut-docs#8565).

func ask() eventPayload {
	return eventPayload{Op: "start", ReaderID: "tmr_1", RequestID: "sale-1:a", Inputs: []inputAsk{
		{Type: "email", Title: "Your email", Description: "For the receipt", Submit: "Send", Skip: "No thanks"},
		{Type: "signature", Title: "Please sign", Required: true}}}
}

func TestInputsStartAsksOnTheReader(t *testing.T) {
	w, api := hookWorld(t)
	if m := answerMap(t, inputsAnswer(api, ask())); m["ok"] != true {
		t.Fatalf("%v", m)
	}
	req, _ := w.last("POST", "/collect_inputs")
	for k, want := range map[string]string{
		"inputs[0][type]": "email", "inputs[0][custom_text][title]": "Your email", "inputs[0][custom_text][description]": "For the receipt",
		"inputs[0][custom_text][submit_button]": "Send", "inputs[0][custom_text][skip_button]": "No thanks", "inputs[0][required]": "false",
		"inputs[1][type]": "signature", "inputs[1][custom_text][title]": "Please sign", "inputs[1][required]": "true", "metadata[ut_request_id]": "sale-1:a",
	} {
		if req.form.Get(k) != want {
			t.Errorf("%s = %q, want %q", k, req.form.Get(k), want)
		}
	}
	if _, sent := req.form["inputs[1][custom_text][skip_button]"]; sent || req.idem != "ut-inputs-sale-1:a" {
		t.Errorf("empty texts are left out, the request id is the key: %q", req.idem)
	}
}

func TestInputsStartRefusesWhatTheReaderCannotShow(t *testing.T) {
	w, api := hookWorld(t)
	for name, mut := range map[string]func(p *eventPayload){
		"none":            func(p *eventPayload) { p.Inputs = nil },
		"six":             func(p *eventPayload) { p.Inputs = make([]inputAsk, 6) },
		"other type":      func(p *eventPayload) { p.Inputs[0].Type = "numeric" }, // could be used to ask for a card number
		"no title":        func(p *eventPayload) { p.Inputs[0].Title = " " },
		"long title":      func(p *eventPayload) { p.Inputs[0].Title = strings.Repeat("é", 41) },
		"long text":       func(p *eventPayload) { p.Inputs[0].Description = strings.Repeat("a", 101) },
		"long submit":     func(p *eventPayload) { p.Inputs[0].Submit = strings.Repeat("a", 31) },
		"long skip":       func(p *eventPayload) { p.Inputs[0].Skip = strings.Repeat("a", 15) },
		"no request id":   func(p *eventPayload) { p.RequestID = "" },
		"odd request id":  func(p *eventPayload) { p.RequestID = "a b" },
		"unknown op":      func(p *eventPayload) { p.Op = "" },
		"not a reader id": func(p *eventPayload) { p.ReaderID = "x/../y" },
	} {
		p := ask()
		mut(&p)
		if m := answerMap(t, inputsAnswer(api, p)); m["ok"] != false {
			t.Errorf("%s: %v", name, m)
		}
	}
	if len(w.reqs) != 0 {
		t.Fatalf("%d calls made", len(w.reqs))
	}
}

func inputsDone(w *capWire) {
	a := w.readers["tmr_1"].Action
	a["status"] = "succeeded"
	a["collect_inputs"].(map[string]any)["inputs"] = []any{
		map[string]any{"type": "email", "skipped": false, "email": map[string]any{"value": "buyer@example.com"}},
		map[string]any{"type": "signature", "skipped": false, "signature": map[string]any{"value": "file_123"}},
	}
}

func TestInputsResult(t *testing.T) {
	w, api := hookWorld(t)
	inputsAnswer(api, ask())
	res := eventPayload{Op: "result", ReaderID: "tmr_1", RequestID: "sale-1:a"}
	if m := answerMap(t, inputsAnswer(api, res)); m["ok"] != true || m["state"] != "waiting" || m["values"] != nil {
		t.Fatalf("%v", m)
	}
	inputsDone(w)
	raw := inputsAnswer(api, res)
	m := answerMap(t, raw)
	v, _ := m["values"].([]any)
	if m["state"] != "done" || len(v) != 2 || v[0].(map[string]any)["value"] != "buyer@example.com" || v[1].(map[string]any)["signed"] != true {
		t.Fatalf("%s", raw)
	}
	if strings.Contains(string(raw), "file_") {
		t.Fatalf("no provider id in the answer: %s", raw)
	}
	// Another sale must never read this customer's answer.
	res.RequestID = "sale-2:a"
	if raw := inputsAnswer(api, res); answerMap(t, raw)["error"] != "not_found" || strings.Contains(string(raw), "buyer") {
		t.Fatalf("%s", raw)
	}
}

func TestInputsResultSkippedInvalidAndTimedOut(t *testing.T) {
	w, api := hookWorld(t)
	inputsAnswer(api, ask())
	inputsDone(w)
	res := eventPayload{Op: "result", ReaderID: "tmr_1", RequestID: "sale-1:a"}
	in := w.readers["tmr_1"].Action["collect_inputs"].(map[string]any)["inputs"].([]any)
	in[0].(map[string]any)["skipped"] = true
	in[1].(map[string]any)["signature"] = map[string]any{"value": nil}
	v := answerMap(t, inputsAnswer(api, res))["values"].([]any)
	if v[0].(map[string]any)["skipped"] != true || v[0].(map[string]any)["value"] != nil || v[1].(map[string]any)["signed"] != false {
		t.Fatalf("%v", v)
	}
	in[0].(map[string]any)["skipped"] = false
	in[0].(map[string]any)["email"] = map[string]any{"value": "a b@c\r\n"}
	v = answerMap(t, inputsAnswer(api, res))["values"].([]any)
	if v[0].(map[string]any)["value"] != nil || v[0].(map[string]any)["invalid"] != true {
		t.Fatalf("%v", v)
	}
	w.readers["tmr_1"].Action["status"] = "failed" // docs: untouched for 2 minutes
	if m := answerMap(t, inputsAnswer(api, res)); m["ok"] != true || m["state"] != "ended" || m["values"] != nil {
		t.Fatalf("%v", m)
	}
}

func TestInputsNeverDisturbAPayment(t *testing.T) {
	w, api := hookWorld(t)
	w.readers["tmr_1"].Action = map[string]any{"type": "process_payment_intent", "status": "in_progress"}
	for _, op := range []string{"start", "cancel"} {
		p := ask()
		p.Op = op
		if m := answerMap(t, inputsAnswer(api, p)); m["ok"] != false {
			t.Errorf("%s: %v", op, m)
		}
	}
	if w.count("POST", "") != 0 {
		t.Fatal("a payment was on the reader")
	}
	w.readers["tmr_1"].Action = nil
	inputsAnswer(api, ask())
	p := ask()
	p.Op = "cancel"
	if m := answerMap(t, inputsAnswer(api, p)); m["ok"] != true || w.readers["tmr_1"].Action != nil {
		t.Fatalf("%v", m)
	}
}

func TestDisplayNeverReplacesARunningAction(t *testing.T) {
	w, api := hookWorld(t)
	show := eventPayload{Op: "show", ReaderID: "tmr_1", Cart: &cartIn{Currency: "gbp", Total: 10, Lines: []cartLine{{Description: "a", Amount: 10}}}}
	for _, typ := range []string{"process_payment_intent", "collect_inputs", "refund_payment", "collect_payment_method", "confirm_payment_intent", "process_setup_intent"} {
		w.readers["tmr_1"].Action = map[string]any{"type": typ, "status": "in_progress"}
		for _, op := range []string{"show", "clear"} {
			show.Op = op
			if m := answerMap(t, displayAnswer(api, show)); m["error"] != "reader_busy" {
				t.Errorf("%s during %s: %v", op, typ, m)
			}
		}
	}
	if w.count("POST", "") != 0 {
		t.Fatal("a running action was disturbed")
	}
	// The cart already shown is replaced, and a finished action is no obstacle.
	for _, a := range []map[string]any{{"type": "set_reader_display", "status": "in_progress"}, {"type": "process_payment_intent", "status": "succeeded"}} {
		w.readers["tmr_1"].Action, show.Op = a, "show"
		if m := answerMap(t, displayAnswer(api, show)); m["ok"] != true {
			t.Errorf("%v: %v", a, m)
		}
	}
}

// A cart on the screen is not a payment: the picker must not call that reader
// busy (Stripe reports set_reader_display as in_progress while it shows).
func TestReaderShowingACartIsReady(t *testing.T) {
	w, api := hookWorld(t)
	w.readers["tmr_1"].Action = map[string]any{"type": "set_reader_display", "status": "in_progress"}
	if s := readerStates(api, []string{"tmr_1"}); s[0].State != "ready" {
		t.Fatalf("%+v", s)
	}
	w.readers["tmr_1"].Action = map[string]any{"type": "collect_inputs", "status": "in_progress"}
	if s := readerStates(api, []string{"tmr_1"}); s[0].State != "busy" {
		t.Fatalf("%+v", s)
	}
}

// cancel_action stops whatever is on the reader. With no basket showing there
// is nothing to clear, and a payment that is just starting must survive.
func TestDisplayClearOnlyWhenABasketIsShowing(t *testing.T) {
	w, api := hookWorld(t)
	clr := eventPayload{Op: "clear", ReaderID: "tmr_1"}
	for name, a := range map[string]map[string]any{
		"nothing":            nil,
		"a finished payment": {"type": "process_payment_intent", "status": "succeeded"},
		"a finished basket":  {"type": "set_reader_display", "status": "succeeded"},
	} {
		w.readers["tmr_1"].Action = a
		if m := answerMap(t, displayAnswer(api, clr)); m["ok"] != true || w.count("POST", "") != 0 {
			t.Errorf("%s: %v, %d calls sent", name, m, w.count("POST", ""))
		}
	}
	w.readers["tmr_1"].Action = map[string]any{"type": "set_reader_display", "status": "in_progress"}
	if m := answerMap(t, displayAnswer(api, clr)); m["ok"] != true || w.count("POST", "/cancel_action") != 1 {
		t.Errorf("basket: %v", m)
	}
}
