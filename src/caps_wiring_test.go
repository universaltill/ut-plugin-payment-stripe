package main

import (
	"encoding/json"
	"testing"
)

func TestCapHookKindRoutesOnlyStripeKeyHooks(t *testing.T) {
	for _, k := range []string{"receipt", "display", "disputes", "tipping", "capture", "release", "increment", "inputs"} {
		if got := capHookKind("payment.stripe." + k); got != k {
			t.Errorf("%s -> %q", k, got)
		}
	}
	for _, ev := range []string{"payment.stripe.authorize", "payment.stripe.refund", "payment.stripe.readers", "payment.stripe.requested",
		"payment.stripe_tap.receipt", "payment.sumup.receipt", "payment.stripe.", "receipt"} {
		if got := capHookKind(ev); got != "" {
			t.Errorf("%s must not route, got %q", ev, got)
		}
	}
}

func TestManifestDeclaresEveryCapabilityHookAndSetting(t *testing.T) {
	var m struct {
		Hooks []struct {
			Event string `json:"event"`
		} `json:"hooks"`
		Settings []struct {
			Key     string `json:"key"`
			Default any    `json:"default_value"`
			Options []struct {
				Value string `json:"value"`
			} `json:"options"`
		} `json:"settings"`
		Permissions []string `json:"permissions"`
	}
	readJSON(t, "../manifest.json", &m)
	have := map[string]bool{}
	for _, h := range m.Hooks {
		have[h.Event] = true
	}
	for _, k := range []string{"receipt", "display", "disputes", "tipping", "capture", "release", "increment", "inputs"} {
		if !have["payment.stripe."+k] {
			t.Errorf("hook payment.stripe.%s not declared", k)
		}
	}
	defaults := map[string]any{"stripe_capture_method": "automatic", "stripe_tip_mode": "account", "stripe_tip_percents": "", "stripe_customer_cancel": false}
	seen := map[string]bool{}
	for _, s := range m.Settings {
		if want, ok := defaults[s.Key]; ok {
			seen[s.Key] = true
			if s.Default != want {
				t.Errorf("%s default %v, want %v (legacy behaviour must stay the default)", s.Key, s.Default, want)
			}
		}
		if s.Key == "stripe_capture_method" && (len(s.Options) != 2 || s.Options[1].Value != captureManual) {
			t.Errorf("capture options %+v", s.Options)
		}
		if s.Key == "stripe_tip_mode" && (len(s.Options) != 2 || s.Options[1].Value != tipModeOff) {
			t.Errorf("tip options %+v", s.Options)
		}
	}
	for k := range defaults {
		if !seen[k] {
			t.Errorf("setting %s not declared", k)
		}
	}
}

// No country limit may appear: Stripe already serves existing shops (owner rule).
func TestManifestHasNoCountryLimit(t *testing.T) {
	var m map[string]json.RawMessage
	readJSON(t, "../manifest.json", &m)
	for _, k := range []string{"countries", "markets"} {
		if _, ok := m[k]; ok {
			t.Errorf("manifest must not carry %q", k)
		}
	}
}

func TestRemapKeyErrorOnlyForHostCredentials(t *testing.T) {
	in := hookFail(declineInvalidKey, nil)
	if string(remapKeyError(in, "")) != string(in) {
		t.Fatal("a setting key keeps invalid_secret_key")
	}
	m := answerMap(t, remapKeyError(in, "live"))
	if m["error"] != declineInvalidHostCredential {
		t.Fatalf("%v", m)
	}
	other := hookFail("not_found", nil)
	if string(remapKeyError(other, "live")) != string(other) {
		t.Fatal("other errors pass through")
	}
}

func TestTruthy(t *testing.T) {
	for v, want := range map[string]bool{"true": true, "1": true, " On ": true, "false": false, "": false, "0": false, "nope": false} {
		if truthy(v) != want {
			t.Errorf("%q", v)
		}
	}
}
