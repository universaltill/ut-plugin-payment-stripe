package main

import (
	"testing"
	"time"
)

// Dark gates: the capability work (ut-docs#8550) and Connect Stripe
// (ADR-0260) are proven only against fakes, so both ship off by default
// behind a plugin setting a shop never sees on the settings screen.

func settingsOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestCapsOptionsAreLegacyWhileThePreviewIsOff(t *testing.T) {
	on := map[string]string{
		"stripe_capture_method":  captureManual,
		"stripe_tip_mode":        tipModeOff,
		"stripe_customer_cancel": "true",
	}
	for _, flag := range []string{"", "false", "0"} {
		m := map[string]string{capsFlagSetting: flag}
		for k, v := range on {
			m[k] = v
		}
		if got := capsOptions(settingsOf(m), "buyer@example.com"); got != (capsOpts{}) {
			t.Errorf("flag %q: options %+v, want the legacy zero value", flag, got)
		}
		if capsHooksEnabled(settingsOf(m)) {
			t.Errorf("flag %q: capability hooks must be refused", flag)
		}
	}
}

func TestCapsOptionsFollowTheSettingsOnceThePreviewIsOn(t *testing.T) {
	m := map[string]string{
		capsFlagSetting:          "true",
		"stripe_capture_method":  captureManual,
		"stripe_tip_mode":        tipModeOff,
		"stripe_customer_cancel": "true",
	}
	want := capsOpts{manual: true, tipOff: true, customerCancel: true, reportTip: true, receiptEmail: "buyer@example.com"}
	if got := capsOptions(settingsOf(m), "buyer@example.com"); got != want {
		t.Fatalf("options %+v, want %+v", got, want)
	}
	if !capsHooksEnabled(settingsOf(m)) {
		t.Fatal("capability hooks must run once the preview is on")
	}
	// Defaults with the preview on: still the legacy charge, tip read back only.
	got := capsOptions(settingsOf(map[string]string{capsFlagSetting: "true", "stripe_capture_method": "automatic", "stripe_tip_mode": "account"}), "")
	if got != (capsOpts{reportTip: true}) {
		t.Fatalf("defaults with the preview on: %+v", got)
	}
}

func TestCapHookAnswersNotEnabledWhileDark(t *testing.T) {
	m := answerMap(t, capHookDark())
	if m["ok"] != false || m["error"] != "not_enabled" {
		t.Fatalf("dark answer %v", m)
	}
}

func TestConnectPanelIsHiddenAndInertWhileDark(t *testing.T) {
	r := newRig(t)
	c := &connectCtx{host: r.h, kv: r.kv, now: func() time.Time { return time.Unix(r.now, 0) }, enabled: false}
	for _, raw := range []string{
		`{"type":"ui.view.ask","payload":{"view":"` + connectView + `"}}`,
		`{"type":"ui.action.ask","payload":{"view":"` + connectView + `","action":"start","approved":{"by":"u_1","role":"manager"}}}`,
		`{"type":"ui.action.ask","payload":{"view":"` + connectView + `","action":"disconnect","approved":{"by":"u_1","role":"manager"}}}`,
	} {
		d := parseViewAnswer(t, c.answer(parseUIEvent([]byte(raw))))
		if len(d.Components) != 0 {
			t.Errorf("%s: dark panel drew %d components (an empty document hides the card)", raw, len(d.Components))
		}
	}
	if len(r.h.calls) != 0 {
		t.Fatalf("dark panel called the host: %v", r.h.calls)
	}
	if r.kv.get(connectStateKey) != "" {
		t.Fatal("dark panel stored a flow")
	}
}

func TestManifestDeclaresBothDarkFlagsOffAndHidden(t *testing.T) {
	var m struct {
		Settings []struct {
			Key      string `json:"key"`
			Type     string `json:"type"`
			Default  any    `json:"default_value"`
			ShowWhen *struct {
				Key string   `json:"key"`
				In  []string `json:"in"`
			} `json:"show_when"`
		} `json:"settings"`
	}
	readJSON(t, "../manifest.json", &m)
	byKey := map[string]int{}
	for i, s := range m.Settings {
		byKey[s.Key] = i
	}
	for _, flag := range []string{capsFlagSetting, connectFlagSetting} {
		i, ok := byKey[flag]
		if !ok {
			t.Errorf("%s not declared", flag)
			continue
		}
		s := m.Settings[i]
		if s.Type != "bool" || s.Default != false {
			t.Errorf("%s must be a bool defaulting to false: %+v", flag, s)
		}
		if s.ShowWhen == nil || s.ShowWhen.Key != "currency" || len(s.ShowWhen.In) != 1 || s.ShowWhen.In[0] != "never" {
			t.Errorf("%s must never show on the settings screen: %+v", flag, s.ShowWhen)
		}
	}
	gated := map[string]string{
		"stripe_capture_method":  capsFlagSetting,
		"stripe_tip_mode":        capsFlagSetting,
		"stripe_tip_percents":    capsFlagSetting,
		"stripe_customer_cancel": capsFlagSetting,
		"credential_source":      connectFlagSetting,
	}
	for key, flag := range gated {
		i, ok := byKey[key]
		if !ok {
			t.Errorf("%s not declared", key)
			continue
		}
		w := m.Settings[i].ShowWhen
		if w == nil || w.Key != flag || len(w.In) != 1 || w.In[0] != "true" {
			t.Errorf("%s must show only when %s is on: %+v", key, flag, w)
		}
	}
}
