package main

import (
	"strings"
	"testing"
)

// recStripe is a fake Stripe API that records every request.
type recStripe struct {
	forms []string
	paths []string
}

func (r *recStripe) call(method, path, form, idemKey string) ([]byte, int, bool) {
	r.paths = append(r.paths, method+" "+path)
	r.forms = append(r.forms, form)
	return []byte(`{"id":"pi_test","status":"succeeded"}`), 200, true
}

func (r *recStripe) madeTestCardPayment() bool {
	for _, f := range r.forms {
		if strings.Contains(f, "pm_card_") {
			return true
		}
	}
	return false
}

func TestNoReaderDeclinesWithoutExplicitSetting(t *testing.T) {
	for _, sk := range []string{"sk_test_abc", "rk_test_abc", "sk_live_abc"} {
		for _, flag := range []string{"", "false", "0", "no"} {
			api := &recStripe{}
			id, reason := chargeWithoutReader(api, sk, flag, "gbp", 250)
			if id != "" || reason != "no_reader_chosen" {
				t.Errorf("key %s flag %q: got (%q,%q), want decline no_reader_chosen", sk[:7], flag, id, reason)
			}
			if len(api.paths) != 0 {
				t.Errorf("key %s flag %q: Stripe was called: %v", sk[:7], flag, api.paths)
			}
		}
	}
}

func TestNoReaderTestCardOnlyWithSettingAndTestKey(t *testing.T) {
	for _, sk := range []string{"sk_test_abc", "rk_test_abc"} {
		api := &recStripe{}
		id, reason := chargeWithoutReader(api, sk, "true", "gbp", 250)
		if id != "pi_test" || reason != "" {
			t.Errorf("%s: got (%q,%q)", sk[:7], id, reason)
		}
		if !api.madeTestCardPayment() || !strings.Contains(api.forms[0], "pm_card_visa") {
			t.Errorf("%s: expected the visa test card, got %v", sk[:7], api.forms)
		}
	}
	api := &recStripe{}
	chargeWithoutReader(api, "sk_test_abc", "true", "gbp", 213)
	if !strings.Contains(api.forms[0], "pm_card_chargeDeclined") {
		t.Errorf("amount ending 13 must use the decline card: %v", api.forms)
	}
}

func TestNoReaderLiveKeyNeverUsesTestCard(t *testing.T) {
	api := &recStripe{}
	id, reason := chargeWithoutReader(api, "sk_live_abc", "true", "gbp", 250)
	if id != "" || reason != "no_reader_chosen" || len(api.paths) != 0 {
		t.Errorf("live key with setting on: got (%q,%q) calls %v", id, reason, api.paths)
	}
}

func TestReaderPresentNeverTestCard(t *testing.T) {
	// A reader id (payload first, then the setting) means the Terminal flow.
	for _, c := range []struct{ payload, setting string }{{"tmr_abc123", ""}, {"", "tmr_abc123"}} {
		id, reason := chooseReader(c.payload, c.setting)
		if id != "tmr_abc123" || reason != "" {
			t.Fatalf("chooseReader(%q,%q) = (%q,%q)", c.payload, c.setting, id, reason)
		}
		if route(id) != routeTerminal {
			t.Errorf("a reader id must route to the Terminal flow")
		}
	}
	if route("") != routeNoReader {
		t.Errorf("no reader id must route to the no-reader path")
	}
}
