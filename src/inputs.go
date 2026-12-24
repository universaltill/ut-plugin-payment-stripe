package main

// Questions on the reader's screen (ut-docs#8566): the customer types an email
// address or signs. Documented (read 2026-12-24):
// docs.stripe.com/terminal/features/collect-inputs and
// docs.stripe.com/api/terminal/readers/collect_inputs: smart readers only, at
// most 5 inputs, text limits below, the values are on the reader's action when
// it succeeded, an untouched screen fails after 2 minutes. The input form is
// not for card or health data, so only email and signature are offered.
//
// The customer may take longer than one plugin call lasts, so op "start" only
// asks; core calls op "result" until the state is not "waiting", or "cancel".
// The texts come from core, already in the shop's language. The request id ties
// an answer to its question: another sale never reads this customer's email.
// Answers are never logged or stored.

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

type inputAsk struct {
	Type        string `json:"type"` // email | signature
	Title       string `json:"title"`
	Description string `json:"description"`
	Submit      string `json:"submit"`
	Skip        string `json:"skip"`
	Required    bool   `json:"required"` // no skip button
}

const (
	actionInputs = "collect_inputs"
	maxInputs    = 5
)

var inputRequestRe = regexp.MustCompile(`^[A-Za-z0-9:._-]{1,128}$`)

// inputsForm builds the form, false when Stripe's limits are not met: a text
// that is too long is refused, never cut in front of a customer.
func inputsForm(asks []inputAsk, requestID string) (string, bool) {
	if len(asks) == 0 || len(asks) > maxInputs {
		return "", false
	}
	form := "metadata[ut_request_id]=" + url.QueryEscape(requestID)
	for i, a := range asks {
		if (a.Type != "email" && a.Type != "signature") || strings.TrimSpace(a.Title) == "" {
			return "", false
		}
		form += fmt.Sprintf("&inputs[%d][type]=%s&inputs[%d][required]=%t", i, a.Type, i, a.Required)
		for _, t := range []struct {
			field, text string
			max         int
		}{{"title", a.Title, 40}, {"description", a.Description, 100}, {"submit_button", a.Submit, 30}, {"skip_button", a.Skip, 14}} {
			if !utf8.ValidString(t.text) || utf8.RuneCountInString(t.text) > t.max {
				return "", false
			}
			if t.text != "" {
				form += fmt.Sprintf("&inputs[%d][custom_text][%s]=%s", i, t.field, url.QueryEscape(t.text))
			}
		}
	}
	return form, true
}

// inputsAction is a reader's collect_inputs action.
type inputsAction struct {
	Status string `json:"status"`
	Ask    struct {
		Inputs []struct {
			Type    string `json:"type"`
			Skipped bool   `json:"skipped"`
			Email   struct {
				Value string `json:"value"`
			} `json:"email"`
			Signature struct {
				Value string `json:"value"`
			} `json:"signature"`
		} `json:"inputs"`
		Metadata map[string]string `json:"metadata"`
	} `json:"collect_inputs"`
}

func inputsAnswer(api stripeAPI, p eventPayload) []byte {
	if !validReaderID(p.ReaderID) {
		return hookFail(declineInvalidReader, nil)
	}
	if !inputRequestRe.MatchString(p.RequestID) {
		return hookFail("invalid_request_id", nil)
	}
	var form string
	switch p.Op {
	case "start":
		f, ok := inputsForm(p.Inputs, p.RequestID)
		if !ok {
			return hookFail("invalid_inputs", nil)
		}
		form = f
	case "result", "cancel":
	default:
		return hookFail("invalid_op", nil)
	}
	rd, reason := readerView(api, p.ReaderID, p.HostMode)
	if reason != "" {
		return hookFail(reason, nil)
	}
	path := "/v1/terminal/readers/" + p.ReaderID
	if p.Op == "start" {
		switch {
		case !rd.online:
			return hookFail("terminal_reader_offline", nil)
		case rd.busy():
			return hookFail("reader_busy", nil)
		}
		return posted(api.call("POST", path+"/collect_inputs", form, idemKey("ut-inputs", p.RequestID)))
	}
	var r struct {
		Action inputsAction `json:"action"`
	}
	if rd.actionType != actionInputs || json.Unmarshal(rd.body, &r) != nil || r.Action.Ask.Metadata["ut_request_id"] != p.RequestID {
		return hookFail("not_found", nil)
	}
	if p.Op == "cancel" {
		if !rd.running {
			return hookOK(nil)
		}
		return posted(api.call("POST", path+"/cancel_action", "", ""))
	}
	switch {
	case rd.running:
		return hookOK(map[string]any{"state": "waiting"})
	case r.Action.Status != "succeeded":
		return hookOK(map[string]any{"state": "ended"})
	}
	values := []map[string]any{}
	for _, in := range r.Action.Ask.Inputs {
		v := map[string]any{"type": cleanASCII(in.Type, 20)}
		switch {
		case in.Skipped:
			v["skipped"] = true
		case in.Type == "signature":
			v["signed"] = in.Signature.Value != "" // the image stays at Stripe (7 days); its file id is not passed on
		case in.Type == "email" && validReceiptEmail(in.Email.Value):
			v["value"] = in.Email.Value
		default:
			v["invalid"] = true
		}
		values = append(values, v)
	}
	return hookOK(map[string]any{"state": "done", "values": values})
}

// posted words the answer of a POST that has nothing else to say.
func posted(body []byte, status int, ok bool) []byte {
	if !ok {
		return hookFail("network_error", nil)
	}
	if status != 200 {
		return hookFail(apiReason(status, body), nil)
	}
	return hookOK(nil)
}
