package main

import (
	"encoding/json"
	"strings"
	"testing"
)

type listStripe struct {
	paths  []string
	status int
	body   string
}

func (l *listStripe) call(method, path, form, idemKey string) ([]byte, int, bool) {
	l.paths = append(l.paths, method+" "+path)
	return []byte(l.body), l.status, true
}

const readersBody = `{"object":"list","has_more":false,"data":[
 {"id":"tmr_S710abc","label":"TESTS710","device_type":"stripe_s710","status":"online","location":"tml_123","serial_number":"SECRET-SERIAL","ip_address":"10.0.0.9"},
 {"id":"tmr_other","label":"Old","device_type":"bbpos_wisepos_e","status":"offline","location":{"id":"tml_456"}}]}`

func TestListReadersMapsFieldsOnly(t *testing.T) {
	api := &listStripe{status: 200, body: readersBody}
	rows, reason := listReaders(api, "")
	if reason != "" || len(rows) != 2 {
		t.Fatalf("rows %v reason %q", rows, reason)
	}
	r := rows[0]
	if r.ID != "tmr_S710abc" || r.Label != "TESTS710" || r.DeviceType != "stripe_s710" || r.Status != "online" || r.Location != "tml_123" {
		t.Errorf("row 0: %+v", r)
	}
	if rows[1].Location != "tml_456" {
		t.Errorf("expanded location object: %+v", rows[1])
	}
	b, _ := json.Marshal(rows)
	if strings.Contains(string(b), "SECRET-SERIAL") || strings.Contains(string(b), "10.0.0.9") {
		t.Errorf("serial/ip leaked: %s", b)
	}
	if api.paths[0] != "GET /v1/terminal/readers?limit=16" {
		t.Errorf("path %q", api.paths[0])
	}
}

func TestListReadersLocationFilterAndBadID(t *testing.T) {
	api := &listStripe{status: 200, body: readersBody}
	listReaders(api, "tml_123")
	if api.paths[0] != "GET /v1/terminal/readers?limit=16&location=tml_123" {
		t.Errorf("path %q", api.paths[0])
	}
	api = &listStripe{status: 200, body: readersBody}
	if _, reason := listReaders(api, "tml_1&x=../"); reason != "invalid_location" || len(api.paths) != 0 {
		t.Errorf("bad location reached Stripe: %q %v", reason, api.paths)
	}
}

func TestListReadersSkipsMalformedIDsAndMapsErrors(t *testing.T) {
	api := &listStripe{status: 200, body: `{"data":[{"id":"tmr_ok1","status":"online"},{"id":"tmr_a/../b"}]}`}
	rows, _ := listReaders(api, "")
	if len(rows) != 1 || rows[0].ID != "tmr_ok1" {
		t.Errorf("rows %+v", rows)
	}
	if _, reason := listReaders(&listStripe{status: 401, body: invalidKeyBody}, ""); reason != declineInvalidKey {
		t.Errorf("401 -> %q", reason)
	}
	if _, reason := listReaders(&listStripe{status: 403, body: `{"error":{"message":"rk_test_secret lacks permission"}}`}, ""); reason != "key_lacks_terminal_read" {
		t.Errorf("403 -> %q", reason)
	}
	if _, reason := listReaders(&listStripe{status: 500, body: `x`}, ""); reason != "stripe_error" {
		t.Errorf("500 -> %q", reason)
	}
}

func TestReadersAnswerListOp(t *testing.T) {
	api := &listStripe{status: 200, body: readersBody}
	out := readersAnswer(api, eventPayload{Op: "list"})
	var got struct {
		Readers []listedReader `json:"readers"`
		Error   string         `json:"error"`
	}
	if err := json.Unmarshal(out, &got); err != nil || len(got.Readers) != 2 {
		t.Fatalf("%s %v", out, err)
	}
	api = &listStripe{status: 403, body: `{}`}
	out = readersAnswer(api, eventPayload{Op: "list"})
	if !strings.Contains(string(out), `"error":"key_lacks_terminal_read"`) || strings.Contains(string(out), "rk_") {
		t.Errorf("%s", out)
	}
}
