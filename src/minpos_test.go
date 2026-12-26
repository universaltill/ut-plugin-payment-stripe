//go:build !wasip1

package main

import (
	"fmt"
	"testing"
)

// A till that lacks ONE imported function cannot start the module: every card
// payment then fails, also when the feature behind the function is switched
// off (v1.13.0 to v1.16.4 on tills before 0.43.0). Those tills do not check
// min_pos_version, so the build itself must fit.
func TestReleaseBuildRunsOnTheOldestTill(t *testing.T) {
	since := map[string]string{ // a universal-till release that has it
		"settings_get": "0.30.22", "storage_get": "0.30.22", "storage_set": "0.30.22", "log_write": "0.30.22", "http_request": "0.30.22",
		"blob_put_open": "0.30.22", "blob_write": "0.30.22", "blob_read": "0.30.22", "blob_commit": "0.30.22", "blob_delete": "0.30.22",
		"blob_get_open": "0.30.22", "blob_list": "0.30.22", "view_query": "0.30.22", "secret_set": "0.30.22",
		"payment_provider_call": "0.36.3", "tap_to_pay_request": "0.36.3", "payment_connect": "0.43.0",
	}
	num := func(v string) int {
		var a, b, c int
		if k, _ := fmt.Sscanf(v, "%d.%d.%d", &a, &b, &c); k != 3 {
			t.Fatalf("version %q", v)
		}
		return a*1_000_000 + b*1_000 + c
	}
	var m manifestFile
	readJSON(t, "../manifest.json", &m)
	imported := 0
	for _, f := range newWasmHost(t).mod.ImportedFunctions() {
		mod, name, _ := f.Import()
		if mod != "ut" {
			continue
		}
		imported++
		v, known := since[name]
		if !known {
			t.Errorf("which till release has %s first? Add it here", name)
		} else if num(v) > num(m.MinPOS) {
			t.Errorf("%s needs till %s, min_pos_version is %s", name, v, m.MinPOS)
		}
	}
	if imported < 10 {
		t.Errorf("found only %d till functions", imported)
	}
}
