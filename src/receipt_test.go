package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Receipts (ut-docs#8564). Stripe's "Provide receipts" page requires account
// type, application name and AID on a printed EMV receipt. Core prints the
// plugin's `receipt_text` from the approve answer under the tender lines.

func TestApprovalCarriesTheCardLinesForThePrintedReceipt(t *testing.T) {
	_, c := capWorld(t, func(c *terminalCharger) { c.slip = true })
	out := c.run()
	want := "VISA **** 4242\nStripe Credit\nAID: A0000000031010\nCREDIT\nAUTH: A1B2C3"
	if !out.approved || out.slip != want {
		t.Fatalf("approved=%v slip %q", out.approved, out.slip)
	}
	if m := approvedFields(1250, "gbp", out); m["receipt_text"] != want {
		t.Fatalf("answer %v", m)
	}
}

func TestHoldCarriesTheCardLinesToo(t *testing.T) {
	_, c := capWorld(t, func(c *terminalCharger) { c.slip, c.hold = true, true })
	if out := c.run(); !out.held || !strings.Contains(out.slip, "AID: A0000000031010") {
		t.Fatalf("%+v", out)
	}
}

func TestNoCardLinesUnlessAskedFor(t *testing.T) {
	w, c := capWorld(t, nil)
	if out := c.run(); out.slip != "" {
		t.Fatalf("slip %q", out.slip)
	}
	if req, _ := w.last("GET", "/v1/payment_intents/pi_1"); req.form.Get("expand[]") != "" {
		t.Fatal("the plain flow must not read the charge")
	}
}

// The slip is a detail: whatever happens to it, the approval stands.
func TestAMissingSlipNeverChangesTheApproval(t *testing.T) {
	w, c := capWorld(t, func(c *terminalCharger) { c.slip = true })
	w.noReceipt = true
	if out := c.run(); !out.approved || out.slip != "" {
		t.Fatalf("no EMV block: %+v", out)
	}
	_, c = capWorld(t, func(c *terminalCharger) { c.slip = true })
	c.api = noExpandAPI{c.api}
	if out := c.run(); !out.approved || out.slip != "" {
		t.Fatalf("read failed: %+v", out)
	}
	// Late in the call nothing optional starts: the till must get its answer.
	w, c = capWorld(t, func(c *terminalCharger) { c.slip = true })
	w.pis["pi_9"] = &capPI{ID: "pi_9", Status: "succeeded", Amount: 1250, Charge: "ch_9"}
	c.start = c.clk.now().Add(-detailBudget)
	c.lastStatus = "succeeded"
	if out := c.paid("pi_9"); !out.approved || out.slip != "" || len(w.reqs) != 0 {
		t.Fatalf("late: %+v calls %d", out, len(w.reqs))
	}
}

type noExpandAPI struct{ inner stripeAPI }

func (a noExpandAPI) call(method, path, form, idem string) ([]byte, int, bool) {
	if strings.Contains(path, "expand") {
		return nil, 0, false
	}
	return a.inner.call(method, path, form, idem)
}

func TestCardLinesLeaveOutWhatIsMissingOrUnsafe(t *testing.T) {
	c := cardPresent{Brand: "mastercard", Last4: "12a4", Receipt: cardReceipt{AID: "A0000000041010", AppName: "bad\x1bname", AccountType: "unknown"}}
	if got := cardSlip(c); got != "MASTERCARD\nAID: A0000000041010" {
		t.Fatalf("%q", got)
	}
	if got := cardSlip(cardPresent{Brand: "visa", Last4: "4242"}); got != "" {
		t.Fatalf("a swipe or a missing EMV block prints nothing: %q", got)
	}
}

// The slip belongs to core's payment row, not to plugin storage.
func TestCardLinesAreNotKeptInPluginStorage(t *testing.T) {
	kv := memKV{}
	out := outcome{approved: true, authCode: "pi_1", slip: "VISA **** 4242\nAID: A0"}
	saveAuthorizeResult(kv, storedFields(approvedFields(1250, "gbp", out)), &recentEntry{ID: "e", Ref: "pi_1", Amount: 1250, At: time.Now().Unix()})
	if raw := kv.get(lastTxnKey); strings.Contains(raw, "4242") || strings.Contains(raw, "receipt_text") {
		t.Fatalf("stored %s", raw)
	}
	b, _ := json.Marshal(approvedFields(1250, "gbp", out))
	if !strings.Contains(string(b), "receipt_text") {
		t.Fatalf("answer %s", b)
	}
}

func TestSlipFollowsThePreviewSwitch(t *testing.T) {
	if o := capsOptions(settingsOf(map[string]string{capsFlagSetting: "true"}), eventPayload{}); !o.slip {
		t.Fatal("preview on: the card lines are read")
	}
	if o := capsOptions(settingsOf(nil), eventPayload{}); o.slip {
		t.Fatal("dark: they are not")
	}
}

func TestLast4IsExactlyFourDigits(t *testing.T) {
	for in, want := range map[string]bool{"4242": true, "": false, "424": false, "42424": false, "4242424242424242": false, "42a2": false} {
		if isLast4(in) != want {
			t.Errorf("isLast4(%q) = %v", in, !want)
		}
	}
}
