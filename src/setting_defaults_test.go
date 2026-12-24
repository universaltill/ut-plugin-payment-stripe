package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ut-docs#8235: the marketplace refuses a setting whose default_value is not
// the JSON type its declared type asks for (v1.11.0: HTTP 422
// manifest_invalid, a bool with the string "false"). scripts/validate.sh runs
// the same checker in CI.
func checkDefaults(t *testing.T, path string) (string, error) {
	t.Helper()
	out, err := exec.Command("python3", "../scripts/check-setting-defaults.py", path).CombinedOutput()
	return string(out), err
}

func TestSettingDefaultsMatchTheirDeclaredType(t *testing.T) {
	for _, f := range []string{"../manifest.json", "../connect-manifest.json"} {
		if out, err := checkDefaults(t, f); err != nil {
			t.Errorf("%s: %v\n%s", f, err, out)
		}
	}
}

func TestSettingDefaultCheckerRefusesWrongTypes(t *testing.T) {
	cases := map[string]struct {
		setting string
		ok      bool
	}{
		"v1.11.0 bool as string": {`{"key":"stripe_test_card_without_reader","type":"bool","default_value":"false"}`, false},
		"bool as number":         {`{"key":"k","type":"bool","default_value":0}`, false},
		"number as string":       {`{"key":"k","type":"number","default_value":"5"}`, false},
		"number as bool":         {`{"key":"k","type":"number","default_value":true}`, false},
		"number with a fraction": {`{"key":"k","type":"number","default_value":1.5}`, false},
		"text as bool":           {`{"key":"k","default_value":false}`, false},
		"choice as number":       {`{"key":"k","type":"choice","default_value":1}`, false},
		"choice not an option":   {`{"key":"k","type":"choice","default_value":"x","options":[{"value":"a"}]}`, false},
		"unknown type":           {`{"key":"k","type":"bolean","default_value":false}`, false},
		"bool":                   {`{"key":"k","type":"bool","default_value":false}`, true},
		"number":                 {`{"key":"k","type":"number","default_value":5}`, true},
		"text":                   {`{"key":"k","default_value":""}`, true},
		"choice":                 {`{"key":"k","type":"choice","default_value":"a","options":[{"value":"a"}]}`, true},
		"no default":             {`{"key":"k","type":"bool"}`, true},
	}
	for name, c := range cases {
		p := filepath.Join(t.TempDir(), "m.json")
		if err := os.WriteFile(p, []byte(`{"settings":[`+c.setting+`]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := checkDefaults(t, p)
		if (err == nil) != c.ok {
			t.Errorf("%s: ok=%v, want %v\n%s", name, err == nil, c.ok, out)
		}
		if !c.ok && !strings.Contains(out, "default_value") && !strings.Contains(out, "unknown type") {
			t.Errorf("%s: the message must name the problem: %s", name, out)
		}
	}
}
