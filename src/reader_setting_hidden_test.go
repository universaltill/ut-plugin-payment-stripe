package main

import "testing"

// ut-docs#8253: the Card reader ID field is gone from the settings screen
// (readers are added on the till's Card readers page), but the declaration of
// stripe_reader_id must STAY. Removing a declared key makes the till's
// ReconcilePluginSettings delete the saved value on plugin upgrade, and tills
// do not enforce min_pos_version today, so an older till would lose its only
// reader source. The key is therefore declared but hidden by a show_when that
// can never be met.
func TestReaderIDSettingDeclaredButNeverShown(t *testing.T) {
	var m struct {
		Settings []struct {
			Key      string `json:"key"`
			Scope    string `json:"scope"`
			Type     string `json:"type"`
			ShowWhen *struct {
				Key string   `json:"key"`
				In  []string `json:"in"`
			} `json:"show_when"`
			Options []struct {
				Value string `json:"value"`
			} `json:"options"`
		} `json:"settings"`
	}
	readJSON(t, "../manifest.json", &m)
	const key = "stripe_reader_id"
	idx := -1
	for i, s := range m.Settings {
		if s.Key == key {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatalf("%s is no longer declared: removing it deletes the saved reader id on plugin upgrade (ReconcilePluginSettings) - keep it declared and hidden (ut-docs#8253)", key)
	}
	s := m.Settings[idx]
	if s.Scope != "register" {
		t.Errorf("%s scope = %q, want register", key, s.Scope)
	}
	if s.ShowWhen == nil {
		t.Fatalf("%s has no show_when: the Card reader ID field would be shown on the settings screen (ut-docs#8253)", key)
	}
	found := false
	for _, c := range m.Settings {
		if c.Key != s.ShowWhen.Key {
			continue
		}
		found = true
		if c.Type != "choice" {
			t.Errorf("show_when controller %q has type %q, want choice", c.Key, c.Type)
		}
		for _, o := range c.Options {
			for _, v := range s.ShowWhen.In {
				if o.Value == v {
					t.Errorf("show_when.in value %q is an option of %q: the field could be shown", v, c.Key)
				}
			}
		}
	}
	if !found {
		t.Errorf("show_when.key %q is not a declared setting", s.ShowWhen.Key)
	}
	if len(s.ShowWhen.In) == 0 {
		t.Errorf("show_when.in is empty")
	}
}
