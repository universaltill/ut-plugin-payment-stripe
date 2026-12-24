package main

import (
	"net/url"
	"strings"
	"testing"
)

// On-reader tips (ut-docs#8562), against the documented rules of
// docs.stripe.com/terminal/features/collecting-tips/on-reader.

func eligible(n int64) *int64 { return &n }

func TestTipScreenOptionsPerPayment(t *testing.T) {
	const skip, elig = "process_config[skip_tipping]", "process_config[tipping][amount_eligible]"
	for name, c := range map[string]struct {
		mut            func(c *terminalCharger)
		wantSkip, want string
	}{
		"whole amount by default":           {func(c *terminalCharger) {}, "", ""},
		"services only":                     {func(c *terminalCharger) { c.tipEligible = eligible(800) }, "", "800"},
		"all of it is the default":          {func(c *terminalCharger) { c.tipEligible = eligible(1250) }, "", ""},
		"nothing to tip on":                 {func(c *terminalCharger) { c.tipEligible = eligible(0) }, "true", ""},
		"wrong basis asks for no tip":       {func(c *terminalCharger) { c.tipEligible = eligible(-5) }, "true", ""},
		"basis above the amount, no tip":    {func(c *terminalCharger) { c.tipEligible = eligible(9999) }, "true", ""},
		"off wins (Stripe refuses both)":    {func(c *terminalCharger) { c.tipOff, c.tipEligible = true, eligible(800) }, "true", ""},
		"tip already taken on the till":     {func(c *terminalCharger) { c.tillTip, c.tipEligible = true, eligible(800) }, "true", ""},
		"a hold has no tip screen, no base": {func(c *terminalCharger) { c.hold, c.tipEligible = true, eligible(800) }, "true", ""},
	} {
		w, ch := capWorld(t, c.mut)
		if out := ch.run(); !out.approved {
			t.Fatalf("%s: %+v", name, out)
		}
		req, _ := w.last("POST", "/process_payment_intent")
		if req.form.Get(skip) != c.wantSkip || req.form.Get(elig) != c.want {
			t.Errorf("%s: form %v", name, req.form)
		}
	}
}

func TestTipFieldsReachTheChargerOnlyWithThePreviewOn(t *testing.T) {
	p := eventPayload{Tip: 100, TipEligible: eligible(800)}
	c := &terminalCharger{}
	applyCaps(c, capsOptions(settingsOf(map[string]string{capsFlagSetting: "true"}), p))
	if !c.tillTip || c.tipEligible == nil || *c.tipEligible != 800 {
		t.Fatalf("%+v", c)
	}
	c = &terminalCharger{}
	applyCaps(c, capsOptions(settingsOf(nil), p))
	if c.tillTip || c.tipEligible != nil {
		t.Fatalf("dark: %+v", c)
	}
}

func TestApplyFixedAmountsAndSmartTips(t *testing.T) {
	w, api := hookWorld(t)
	m := answerMap(t, tippingAnswer(api, eventPayload{Op: "apply", ReaderID: "tmr_1", TipAmounts: []int64{100, 200, 300}}, []int{10, 15, 20}, "gbp"))
	req, _ := w.last("POST", "/v1/terminal/configurations")
	if m["ok"] != true || strings.Join(req.form["tipping[gbp][fixed_amounts][]"], ",") != "100,200,300" || len(req.form["tipping[gbp][percentages][]"]) != 0 {
		t.Fatalf("amounts named by the till replace the saved percentages: %v form %v", m, req.form)
	}
	m = answerMap(t, tippingAnswer(api, eventPayload{Op: "apply", ReaderID: "tmr_1", TipAmounts: []int64{100, 200, 300}, TipPercents: []int{10, 15, 20}, TipSwitchAt: 1000}, nil, "gbp"))
	if m["ok"] != true {
		t.Fatalf("%v", m)
	}
	m = answerMap(t, tippingAnswer(api, eventPayload{Op: "status", ReaderID: "tmr_1"}, nil, "gbp"))
	if m["configured"] != true || m["threshold"] != float64(1000) || len(m["amounts"].([]any)) != 3 || len(m["percentages"].([]any)) != 3 || m["scope"] != "location" {
		t.Fatalf("%v", m)
	}
}

func TestApplyRefusesIncompleteTipSets(t *testing.T) {
	w, api := hookWorld(t)
	for name, p := range map[string]eventPayload{
		"two amounts":                {TipAmounts: []int64{100, 200}},
		"zero amount":                {TipAmounts: []int64{0, 100, 200}},
		"same amount twice":          {TipAmounts: []int64{100, 100, 200}},
		"both without a threshold":   {TipAmounts: []int64{100, 200, 300}, TipPercents: []int{10, 15, 20}},
		"threshold with one set":     {TipPercents: []int{10, 15, 20}, TipSwitchAt: 1000},
		"negative threshold":         {TipAmounts: []int64{100, 200, 300}, TipPercents: []int{10, 15, 20}, TipSwitchAt: -1},
		"threshold and nothing else": {TipSwitchAt: 1000},
	} {
		p.Op, p.ReaderID = "apply", "tmr_1"
		if m := answerMap(t, tippingAnswer(api, p, []int{10, 15, 20}, "gbp")); m["ok"] != false || m["error"] != "invalid_tips" {
			t.Errorf("%s: %v", name, m)
		}
	}
	if len(w.reqs) != 0 {
		t.Fatalf("%d calls made", len(w.reqs))
	}
}

// Docs: with more than one currency in a Configuration every currency needs the
// same keys. Another currency's tips are kept, and a clash is refused by us.
func TestApplyKeepsOtherCurrenciesAndRefusesAClash(t *testing.T) {
	w, api := hookWorld(t)
	w.locs["tml_1"] = "tmc_7"
	w.cfgs["tmc_7"] = url.Values{"tipping[eur][percentages][]": {"5", "10", "12"}}
	p := eventPayload{Op: "apply", ReaderID: "tmr_1"}
	if m := answerMap(t, tippingAnswer(api, p, []int{10, 15, 20}, "gbp")); m["ok"] != true {
		t.Fatalf("%v", m)
	}
	f := w.cfgs["tmc_7"]
	if strings.Join(f["tipping[eur][percentages][]"], ",") != "5,10,12" || strings.Join(f["tipping[gbp][percentages][]"], ",") != "10,15,20" {
		t.Fatalf("form %v", f)
	}
	posts := w.count("POST", "")
	p.TipAmounts = []int64{100, 200, 300}
	if m := answerMap(t, tippingAnswer(api, p, nil, "gbp")); m["error"] != "tipping_currency_conflict" || w.count("POST", "") != posts {
		t.Fatalf("%v", m)
	}
}

func TestApplyThatDidNotTakeIsNotReportedAsDone(t *testing.T) {
	w, api := hookWorld(t)
	w.locs["tml_1"] = "tmc_7"
	w.cfgs["tmc_7"] = url.Values{"tipping[gbp][percentages][]": {"1", "2", "3"}}
	w.keepOldTips = true
	if m := answerMap(t, tippingAnswer(api, eventPayload{Op: "apply", ReaderID: "tmr_1"}, []int{10, 15, 20}, "gbp")); m["ok"] != false || m["error"] != "tipping_not_applied" {
		t.Fatalf("%v", m)
	}
}

// A location without its own tips inherits the account default (docs:
// terminal/fleet/configurations-overview): "not configured" would be wrong.
func TestStatusFallsBackToTheAccountDefault(t *testing.T) {
	w, api := hookWorld(t)
	w.cfgs["tmc_default"] = url.Values{"tipping[gbp][percentages][]": {"10", "15", "20"}}
	for _, override := range []string{"", "tmc_8"} {
		w.locs["tml_1"] = override
		w.cfgs["tmc_8"] = url.Values{}
		if m := answerMap(t, tippingAnswer(api, eventPayload{Op: "status", ReaderID: "tmr_1"}, nil, "gbp")); m["configured"] != true || m["scope"] != "account" {
			t.Fatalf("override %q: %v", override, m)
		}
	}
	if w.count("POST", "") != 0 {
		t.Fatal("status is read-only")
	}
}

// ADR-0260 s5: a hook never acts on a reader of the other mode.
func TestReaderHooksRefuseAReaderInTheOtherMode(t *testing.T) {
	w, api := hookWorld(t)
	w.readers["tmr_1"].Livemode = true
	p := eventPayload{ReaderID: "tmr_1", HostMode: "test", HostCredential: "tok",
		Cart: &cartIn{Currency: "gbp", Total: 10, Lines: []cartLine{{Description: "a", Amount: 10}}}}
	p.Op = "show"
	if m := answerMap(t, displayAnswer(api, p)); m["error"] != "reader_mode_mismatch" {
		t.Errorf("display: %v", m)
	}
	p.Op = "apply"
	if m := answerMap(t, tippingAnswer(api, p, []int{10, 15, 20}, "gbp")); m["error"] != "reader_mode_mismatch" {
		t.Errorf("tipping: %v", m)
	}
	if w.count("POST", "") != 0 {
		t.Fatal("no write may be made")
	}
}
