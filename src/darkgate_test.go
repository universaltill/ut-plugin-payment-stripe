package main

import (
	"encoding/json"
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
		if got := capsOptions(settingsOf(m), eventPayload{Email: "buyer@example.com"}); got != (capsOpts{}) {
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
	want := capsOpts{manual: true, tipOff: true, customerCancel: true, reportTip: true, slip: true, receiptEmail: "buyer@example.com"}
	if got := capsOptions(settingsOf(m), eventPayload{Email: "buyer@example.com"}); got != want {
		t.Fatalf("options %+v, want %+v", got, want)
	}
	if !capsHooksEnabled(settingsOf(m)) {
		t.Fatal("capability hooks must run once the preview is on")
	}
	// Defaults with the preview on: still the legacy charge, tip read back only.
	got := capsOptions(settingsOf(map[string]string{capsFlagSetting: "true", "stripe_capture_method": "automatic", "stripe_tip_mode": "account"}), eventPayload{})
	if got != (capsOpts{reportTip: true, slip: true}) {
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
	for _, flag := range []string{capsFlagSetting} {
		i, ok := byKey[flag]
		if !ok {
			t.Errorf("%s not declared", flag)
			continue
		}
		s := m.Settings[i]
		if s.Type != "bool" || s.Default != false {
			t.Errorf("%s must be a bool defaulting to false: %+v", flag, s)
		}
		// A bool controller: a choice controller holding a value outside its
		// options (an old free-text currency) would show the field (core
		// showWhenHidden).
		if s.ShowWhen == nil || s.ShowWhen.Key != "stripe_test_card_without_reader" || len(s.ShowWhen.In) != 1 || s.ShowWhen.In[0] != "never" {
			t.Errorf("%s must never show on the settings screen: %+v", flag, s.ShowWhen)
		}
	}
	gated := map[string]string{
		"stripe_capture_method":  capsFlagSetting,
		"stripe_tip_mode":        capsFlagSetting,
		"stripe_tip_percents":    capsFlagSetting,
		"stripe_customer_cancel": capsFlagSetting,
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

func TestDarkFlagControllerIsABool(t *testing.T) {
	var m struct {
		Settings []struct {
			Key  string `json:"key"`
			Type string `json:"type"`
		} `json:"settings"`
	}
	readJSON(t, "../manifest.json", &m)
	for _, s := range m.Settings {
		if s.Key == "stripe_test_card_without_reader" && s.Type == "bool" {
			return
		}
	}
	t.Fatal("stripe_test_card_without_reader must stay a bool (it controls the hidden flags)")
}

// While dark, the release manifest carries none of the Connect Stripe
// surface: core draws a /menu tile for every page entry (a slot entry too),
// and a till below 0.43.0 rejects a payments.providers slot. The surface
// lives in connect-manifest.json, merged only by scripts/dev-bundle.sh and,
// when Connect Stripe goes live, into manifest.json by a reviewed release.
func TestReleaseManifestCarriesNoConnectSurfaceWhileDark(t *testing.T) {
	var m manifestFile
	readJSON(t, "../manifest.json", &m)
	for _, e := range m.Entries {
		if e["type"] == "page" || e["slot"] != nil {
			t.Errorf("page/slot entry in the release manifest: %v", e)
		}
		if e["key"] == connectProvider && e["config"] != nil {
			t.Errorf("payment entry carries connect config: %v", e["config"])
		}
	}
	for _, h := range m.Hooks {
		if h.Event == "ui.view.ask" || h.Event == "ui.action.ask" {
			t.Errorf("hook %s in the release manifest", h.Event)
		}
	}
	for _, p := range m.Permissions {
		if p == "ui:page" || p == "secret:write" || p == "ui:slot:payments.providers" {
			t.Errorf("permission %s in the release manifest", p)
		}
	}
	if m.MinPOS != "0.36.3" {
		t.Errorf("min_pos_version %s, want 0.36.3 while Connect Stripe is dark", m.MinPOS)
	}
	var raw map[string]any
	readJSON(t, "../manifest.json", &raw)
	if raw["link_hosts"] != nil {
		t.Errorf("link_hosts in the release manifest")
	}
	for _, s := range raw["settings"].([]any) {
		if k := s.(map[string]any)["key"]; k == "credential_source" || k == connectFlagSetting {
			t.Errorf("setting %v in the release manifest", k)
		}
	}
}

func TestChargerOptionsWiring(t *testing.T) {
	all := map[string]string{"stripe_capture_method": captureManual, "stripe_tip_mode": tipModeOff, "stripe_customer_cancel": "true"}
	// Dark: every capability setting on, the flag off -> the legacy request.
	wDark, cDark := capWorld(t, nil)
	applyCaps(cDark, capsOptions(settingsOf(all), eventPayload{Email: "buyer@example.com"}))
	wDark.tipEnabled, wDark.tipPicked = true, 150
	out := cDark.run()
	wLegacy, cLegacy := capWorld(t, nil)
	wLegacy.tipEnabled, wLegacy.tipPicked = true, 150
	legacy := cLegacy.run()
	if !out.approved || !legacy.approved {
		t.Fatalf("dark %+v legacy %+v", out, legacy)
	}
	dReq, _ := wDark.last("POST", "/v1/payment_intents")
	lReq, _ := wLegacy.last("POST", "/v1/payment_intents")
	if dReq.form.Encode() != lReq.form.Encode() {
		t.Fatalf("dark create body differs from legacy:\n%s\n%s", dReq.form.Encode(), lReq.form.Encode())
	}
	dProc, _ := wDark.last("POST", "/process_payment_intent")
	lProc, _ := wLegacy.last("POST", "/process_payment_intent")
	if dProc.form.Encode() != lProc.form.Encode() {
		t.Fatalf("dark process body differs from legacy:\n%s\n%s", dProc.form.Encode(), lProc.form.Encode())
	}
	if reportedTip(out, capsOptions(settingsOf(all), eventPayload{})) != 0 {
		t.Fatal("dark authorize must report no tip_amount")
	}
	// Preview on: the options reach the charger and the tip is reported.
	on := map[string]string{capsFlagSetting: "true"}
	for k, v := range all {
		on[k] = v
	}
	_, cOn := capWorld(t, nil)
	applyCaps(cOn, capsOptions(settingsOf(on), eventPayload{Email: "buyer@example.com"}))
	if !cOn.manual || !cOn.tipOff || !cOn.customerCancel || cOn.receiptEmail != "buyer@example.com" {
		t.Fatalf("options not applied: %+v", cOn)
	}
	if reportedTip(outcome{approved: true, tip: 150}, capsOptions(settingsOf(on), eventPayload{})) != 150 {
		t.Fatal("preview on must report the tip")
	}
}

func TestCapHookAnswerDarkMakesNoCall(t *testing.T) {
	w, srv := newCapWire(t)
	api := httpStripe{srv.URL}
	for _, kind := range []string{"receipt", "display", "disputes", "tipping", "capture", "release", "increment", "inputs"} {
		m := answerMap(t, capHookAnswer(kind, settingsOf(map[string]string{"stripe_secret_key": "sk_test_x"}), api, eventPayload{TransactionRef: "pi_1", ReaderID: "tmr_1"}, ""))
		if m["ok"] != false || m["error"] != "not_enabled" {
			t.Errorf("%s dark answer %v", kind, m)
		}
	}
	if len(w.reqs) != 0 {
		t.Fatalf("dark hooks called Stripe %d times", len(w.reqs))
	}
}

// readConnectManifest decodes manifest.json with connect-manifest.json merged
// in, the same merge as scripts/connect-manifest.py (the shape Connect Stripe
// ships in once it goes live).
func readConnectManifest(t *testing.T, v any) {
	t.Helper()
	var m, f map[string]any
	readJSON(t, "../manifest.json", &m)
	readJSON(t, "../connect-manifest.json", &f)
	m["min_pos_version"] = f["min_pos_version"]
	perms := m["permissions"].([]any)
	have := map[any]bool{}
	for _, p := range perms {
		have[p] = true
	}
	for _, p := range f["permissions"].([]any) {
		if !have[p] {
			perms = append(perms, p)
		}
	}
	m["permissions"] = perms
	cfg := f["entry_config"].(map[string]any)
	entries := m["entries"].([]any)
	for _, e := range entries {
		em := e.(map[string]any)
		if c, ok := cfg[em["key"].(string)]; ok {
			em["config"] = c
		}
	}
	m["entries"] = append(entries, f["entries"].([]any)...)
	m["settings"] = append(m["settings"].([]any), f["settings"].([]any)...)
	m["hooks"] = append(m["hooks"].([]any), f["hooks"].([]any)...)
	m["link_hosts"] = f["link_hosts"]
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

func TestConnectFlagIsOffAndHiddenInTheConnectSurface(t *testing.T) {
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
	readConnectManifest(t, &m)
	found := false
	for _, s := range m.Settings {
		if s.Key == connectFlagSetting {
			found = true
			if s.Type != "bool" || s.Default != false || s.ShowWhen == nil || s.ShowWhen.Key != "stripe_test_card_without_reader" || s.ShowWhen.In[0] != "never" {
				t.Errorf("%s must be a hidden bool defaulting to false: %+v", connectFlagSetting, s)
			}
		}
		if s.Key == "credential_source" && (s.ShowWhen == nil || s.ShowWhen.Key != connectFlagSetting || s.ShowWhen.In[0] != "true") {
			t.Errorf("credential_source must show only while %s is on: %+v", connectFlagSetting, s.ShowWhen)
		}
	}
	if !found {
		t.Fatalf("%s not declared in connect-manifest.json", connectFlagSetting)
	}
}
