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

// --- ADR-0260 s4-s5 (ut-docs#8203): host-supplied credential + mode ---

const testModeReaders = `{"data":[{"id":"tmr_T1","label":"A","device_type":"stripe_s710","status":"online","livemode":false,"location":"tml_1","serial_number":"SN","ip_address":"1.2.3.4"}]}`
const liveModeReaders = `{"data":[{"id":"tmr_L1","label":"B","device_type":"stripe_s710","status":"online","livemode":true,"location":"tml_1"}]}`

func TestListWithHostCredential_ReturnsReaders(t *testing.T) {
	api := &listStripe{status: 200, body: testModeReaders}
	var usedKey string
	mk := func(sk string) stripeAPI { usedKey = sk; return api }
	p := eventPayload{Op: "list", HostCredential: "oauth-token-abc123", HostMode: "test"}
	out := readersAnswerFor(p, "", mk) // the stripe_secret_key setting is empty
	var got struct {
		Readers []listedReader `json:"readers"`
		Error   string         `json:"error"`
	}
	if err := json.Unmarshal(out, &got); err != nil || got.Error != "" || len(got.Readers) != 1 || got.Readers[0].ID != "tmr_T1" {
		t.Fatalf("%s %v", out, err)
	}
	if usedKey != "oauth-token-abc123" {
		t.Errorf("host credential not used for the call: %q", usedKey)
	}
	if got.Readers[0].Livemode {
		t.Errorf("livemode should be false: %+v", got.Readers[0])
	}
	s := string(out)
	for _, leak := range []string{"oauth-token-abc123", "SN", "1.2.3.4"} {
		if strings.Contains(s, leak) {
			t.Errorf("answer leaks %q: %s", leak, s)
		}
	}
}

func TestListRefusesLivemodeTrueUnderTestMode(t *testing.T) {
	api := &listStripe{status: 200, body: liveModeReaders}
	rows, reason := listReadersMode(api, "", "test")
	if reason != "reader_mode_mismatch" || len(rows) != 0 {
		t.Fatalf("rows %v reason %q", rows, reason)
	}
	// live host mode with a test reader is refused too; matching modes pass.
	if _, reason := listReadersMode(&listStripe{status: 200, body: testModeReaders}, "", "live"); reason != "reader_mode_mismatch" {
		t.Errorf("test reader under live mode: %q", reason)
	}
	if rows, reason := listReadersMode(&listStripe{status: 200, body: liveModeReaders}, "", "live"); reason != "" || len(rows) != 1 || !rows[0].Livemode {
		t.Errorf("live under live: %v %q", rows, reason)
	}
	// A reader with no livemode field cannot be proven to match: fail closed.
	if _, reason := listReadersMode(&listStripe{status: 200, body: `{"data":[{"id":"tmr_X1"}]}`}, "", "test"); reason != "reader_mode_mismatch" {
		t.Errorf("missing livemode: %q", reason)
	}
}

func TestListWithHostCredentialStaysBounded(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(`{"data":[`)
	for i := 0; i < 40; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString(`{"id":"tmr_B` + strings.Repeat("x", 1) + string(rune('a'+i%26)) + string(rune('a'+i/26)) + `","livemode":false}`)
	}
	sb.WriteString(`]}`)
	rows, reason := listReadersMode(&listStripe{status: 200, body: sb.String()}, "", "test")
	if reason != "" || len(rows) != 16 {
		t.Fatalf("%d rows reason %q", len(rows), reason)
	}
}
