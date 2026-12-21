package main

// "Connect Stripe from the till" (ADR-0260 amendment 2b, moved out of core
// into this plugin: slot payments.providers). Pure logic against a fake host:
// the states, the wording keys, the error mapping and the rules the old core
// screen had (stripe_connect_test.go in universal-till), ported.

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

const (
	testInstall = "https://marketplace.stripe.com/oauth/v2/authorize?state=STATESECRET0123456789"
	testNow     = int64(1_800_000_000)
)

type connCall struct {
	op   string
	body string
}

// fakeConnectHost scripts payment_connect and secret_set.
type fakeConnectHost struct {
	calls     []connCall
	answers   map[string][]string // op -> answers in order (the last repeats)
	rc        map[string]int32    // op -> host code (negative = refused)
	n         map[string]int
	ownKey    bool
	secretSet []string // "key=value"
	secretRC  int32
}

func newHost() *fakeConnectHost {
	return &fakeConnectHost{answers: map[string][]string{}, rc: map[string]int32{}, n: map[string]int{}}
}

func (h *fakeConnectHost) say(op string, answers ...string) *fakeConnectHost {
	h.answers[op] = answers
	return h
}

func (h *fakeConnectHost) connect(provider, op string, req []byte) ([]byte, int32) {
	if provider != "stripe" {
		panic("provider must be stripe, got " + provider)
	}
	h.calls = append(h.calls, connCall{op, string(req)})
	if rc := h.rc[op]; rc < 0 {
		return nil, rc
	}
	list := h.answers[op]
	if len(list) == 0 {
		return []byte(`{}`), 2
	}
	i := h.n[op]
	h.n[op]++
	if i >= len(list) {
		i = len(list) - 1
	}
	return []byte(list[i]), int32(len(list[i]))
}

func (h *fakeConnectHost) secretSetKey(key, value string) int32 {
	h.secretSet = append(h.secretSet, key+"="+value)
	return h.secretRC
}

func (h *fakeConnectHost) hasOwnKey() bool { return h.ownKey }

func (h *fakeConnectHost) count(op string) int {
	n := 0
	for _, c := range h.calls {
		if c.op == op {
			n++
		}
	}
	return n
}

func (h *fakeConnectHost) last(op string) string {
	for i := len(h.calls) - 1; i >= 0; i-- {
		if h.calls[i].op == op {
			return h.calls[i].body
		}
	}
	return ""
}

func startOK() string {
	return fmt.Sprintf(`{"flow_id":"flow_1","install_url":%q,"expires_in":600}`, testInstall)
}

const (
	statusOff  = `{"state":"none","credential_source":"none","health":{"held":false}}`
	statusWait = `{"state":"waiting","credential_source":"none"}`
	statusConf = `{"state":"pending_confirm","account_label":"Cafe Ltd","account_suffix":"ab12","mode":"test","credential_source":"none"}`
	confirmOK  = `{"account_label":"Cafe Ltd","account_suffix":"ab12","mode":"test","livemode":false,"replaced_source":""}`
)

func errAns(code string) string { return `{"error":{"code":"` + code + `"}}` }

func connectedStatus(held bool, exp time.Time, failure string) string {
	e := ""
	if !exp.IsZero() {
		e = exp.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf(`{"state":"none","credential_source":"app","health":{"held":%t,"expires_at":%q,"mode":"test","account_label":"Cafe Ltd","failure":%q}}`, held, e, failure)
}

type rig struct {
	t   *testing.T
	h   *fakeConnectHost
	kv  memKV
	now int64
}

func newRig(t *testing.T) *rig {
	t.Helper()
	devInstallHosts = false
	t.Cleanup(func() { devInstallHosts = devInstallBuild })
	return &rig{t: t, h: newHost(), kv: memKV{}, now: testNow}
}

func (r *rig) ctx() *connectCtx {
	return &connectCtx{host: r.h, kv: r.kv, now: func() time.Time { return time.Unix(r.now, 0) }, enabled: true}
}

func (r *rig) view() viewDoc {
	r.t.Helper()
	return r.ask(`{"type":"ui.view.ask","payload":{"view":"` + connectView + `"}}`)
}

func (r *rig) act(action string, approved bool) viewDoc {
	r.t.Helper()
	ap := ""
	if approved {
		ap = `,"approved":{"by":"u_1","role":"manager"}`
	}
	return r.ask(`{"type":"ui.action.ask","payload":{"view":"` + connectView + `","action":"` + action + `"` + ap + `}}`)
}

func (r *rig) ask(raw string) viewDoc {
	r.t.Helper()
	ev := parseUIEvent([]byte(raw))
	out := r.ctx().answer(ev)
	d := parseViewAnswer(r.t, out)
	validateViewDoc(r.t, d)
	return d
}

// ---- document model used by the tests ----

type viewDoc struct {
	Raw        []byte
	Hidden     bool // components: []
	Components []map[string]any
	Refresh    int
	Title      map[string]any
}

func parseViewAnswer(t *testing.T, out []byte) viewDoc {
	t.Helper()
	var a struct {
		Document struct {
			Version    int              `json:"version"`
			Title      map[string]any   `json:"title"`
			Refresh    *struct{ E int } `json:"-"`
			Components []map[string]any `json:"components"`
		} `json:"document"`
	}
	if err := json.Unmarshal(out, &a); err != nil {
		t.Fatalf("answer is not JSON: %v: %s", err, out)
	}
	var raw struct {
		Document struct {
			Refresh struct {
				EveryS int `json:"every_s"`
			} `json:"refresh"`
		} `json:"document"`
	}
	_ = json.Unmarshal(out, &raw)
	if a.Document.Version != 1 {
		t.Fatalf("document version = %d: %s", a.Document.Version, out)
	}
	return viewDoc{Raw: out, Hidden: len(a.Document.Components) == 0, Components: a.Document.Components, Refresh: raw.Document.Refresh.EveryS, Title: a.Document.Title}
}

func (d viewDoc) find(typ string) []map[string]any {
	var out []map[string]any
	for _, c := range d.Components {
		if c["type"] == typ {
			out = append(out, c)
		}
	}
	return out
}

func (d viewDoc) button(action string) map[string]any {
	for _, c := range d.find("button") {
		if c["action"] == action {
			return c
		}
	}
	return nil
}

func (d viewDoc) hasKey(key string) bool { return strings.Contains(string(d.Raw), `"key":"`+key+`"`) }
func (d viewDoc) has(s string) bool      { return strings.Contains(string(d.Raw), s) }

func (d viewDoc) notice() string {
	for _, c := range d.find("notice") {
		if t, ok := c["text"].(map[string]any); ok {
			if k, _ := t["key"].(string); strings.HasPrefix(k, "payment_stripe.connect.notice.") {
				return strings.TrimPrefix(k, "payment_stripe.connect.notice.")
			}
		}
	}
	return ""
}

var enLocale = func() map[string]string {
	b, err := os.ReadFile("../locales/en.json")
	if err != nil {
		panic(err)
	}
	m := map[string]string{}
	if err := json.Unmarshal(b, &m); err != nil {
		panic(err)
	}
	return m
}()

var knownTypes = map[string]bool{"heading": true, "text": true, "notice": true, "stat_tiles": true, "button": true, "qr": true, "link": true}

// validateViewDoc applies the documented v1 rules the till would apply, so a
// document that the till would refuse fails here, not on the device.
func validateViewDoc(t *testing.T, d viewDoc) {
	t.Helper()
	if len(d.Components) > 200 {
		t.Fatalf("too many components")
	}
	checkText := func(where string, v any) {
		m, ok := v.(map[string]any)
		if !ok || len(m) != 1 {
			t.Fatalf("%s: TEXT must be exactly one of key/literal: %v", where, v)
		}
		if k, ok := m["key"].(string); ok {
			if enLocale[k] == "" {
				t.Fatalf("%s: key %q has no text in locales/en.json", where, k)
			}
		} else if l, ok := m["literal"].(string); !ok || len(l) > 4096 {
			t.Fatalf("%s: bad literal %v", where, v)
		}
	}
	if d.Title != nil {
		checkText("title", d.Title)
	}
	var raw struct {
		Document map[string]json.RawMessage `json:"document"`
	}
	_ = json.Unmarshal(d.Raw, &raw)
	for k := range raw.Document {
		switch k {
		case "version", "title", "components", "refresh":
		default:
			t.Fatalf("unknown document field %q", k)
		}
	}
	if d.Refresh != 0 && (d.Refresh < 3 || d.Refresh > 60) {
		t.Fatalf("refresh every_s %d outside 3..60", d.Refresh)
	}
	qrs := 0
	for i, c := range d.Components {
		typ, _ := c["type"].(string)
		if !knownTypes[typ] {
			t.Fatalf("component %d: unknown type %q", i, typ)
		}
		allowed := map[string][]string{
			"heading":    {"type", "text"},
			"text":       {"type", "text"},
			"notice":     {"type", "level", "text"},
			"stat_tiles": {"type", "tiles"},
			"qr":         {"type", "data", "label"},
			"link":       {"type", "href", "label"},
			"button":     {"type", "action", "label", "style", "approve", "approve_summary", "approve_context"},
		}[typ]
		for k := range c {
			ok := false
			for _, a := range allowed {
				ok = ok || a == k
			}
			if !ok {
				t.Fatalf("component %d (%s): unknown field %q", i, typ, k)
			}
		}
		switch typ {
		case "heading", "text":
			checkText(typ, c["text"])
		case "notice":
			checkText(typ, c["text"])
			if l := c["level"]; l != "info" && l != "warn" && l != "error" {
				t.Fatalf("notice level %v", l)
			}
		case "stat_tiles":
			for _, tl := range c["tiles"].([]any) {
				tm := tl.(map[string]any)
				checkText("tile label", tm["label"])
				switch tm["value"].(type) {
				case string, float64, nil:
				default:
					t.Fatalf("tile value %v", tm["value"])
				}
			}
		case "qr":
			qrs++
			data, _ := c["data"].(string)
			if len(data) < 1 || len(data) > 1024 {
				t.Fatalf("qr data length %d", len(data))
			}
			if c["label"] != nil {
				checkText("qr label", c["label"])
			}
		case "link":
			href, _ := c["href"].(string)
			if !installLinkOK(href) || len(href) > 1024 {
				t.Fatalf("link href %q would be refused by the till", href)
			}
			checkText("link label", c["label"])
		case "button":
			if !regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,63}$`).MatchString(c["action"].(string)) {
				t.Fatalf("bad action %v", c["action"])
			}
			checkText("button label", c["label"])
			if a, has := c["approve"]; has {
				if a != "manager" {
					t.Fatalf("approve must be manager, got %v", a)
				}
				checkText("approve_summary", c["approve_summary"])
				if ctx, ok := c["approve_context"].([]any); ok {
					if len(ctx) > 2 {
						t.Fatalf("approve_context has %d entries", len(ctx))
					}
					for _, x := range ctx {
						checkText("approve_context", x)
					}
				}
			} else if c["approve_summary"] != nil || c["approve_context"] != nil {
				t.Fatalf("approve_summary/context without approve")
			}
		}
	}
	if qrs > 8 {
		t.Fatalf("too many qr")
	}
}

// ---- idle ----

func TestIdleNotConnected_ShowsConnectWithManagerApprovalAndNoCloudAsk(t *testing.T) {
	r := newRig(t)
	r.h.say("status", statusOff)
	d := r.view()
	b := d.button("start")
	if b == nil {
		t.Fatalf("no start button: %s", d.Raw)
	}
	if b["approve"] != "manager" {
		t.Fatalf("start must need the manager PIN: %v", b)
	}
	if r.h.count("start") != 0 || r.h.count("confirm") != 0 {
		t.Fatalf("an idle screen must not start anything: %v", r.h.calls)
	}
	if d.Refresh != 0 {
		t.Fatalf("idle not-connected screen must not refresh, got %d", d.Refresh)
	}
	if d.button("disconnect") != nil || len(d.find("qr")) != 0 {
		t.Fatalf("unexpected parts on the idle screen")
	}
	if got := r.h.last("status"); got != `{}` {
		t.Fatalf("idle status must be health-only {}, got %s", got)
	}
}

func TestIdle_HostRefusesOnAnAdditionalTill_HidesTheCard(t *testing.T) {
	r := newRig(t)
	r.h.rc["status"] = -2
	if d := r.view(); !d.Hidden {
		t.Fatalf("card must be hidden (components: []): %s", d.Raw)
	}
}

func TestIdleConnected_ShowsAccountChipDisconnectAndRefreshes(t *testing.T) {
	r := newRig(t)
	exp := time.Unix(r.now, 0).Add(40 * time.Minute)
	r.h.say("status", connectedStatus(true, exp, ""))
	d := r.view()
	if !d.hasKey("payment_stripe.connect.connected_test") || !d.has("Cafe Ltd") {
		t.Fatalf("connected heading + account name missing: %s", d.Raw)
	}
	if d.has(`"value":40`) || d.has("minutes_left") {
		t.Fatalf("the minutes of card access left are an internal detail, not shown: %s", d.Raw)
	}
	// connected body: status line, account tile, one-line note, Disconnect + its warning
	var kinds []string
	for _, c := range d.Components {
		kinds = append(kinds, fmt.Sprint(c["type"]))
	}
	if strings.Join(kinds, ",") != "text,stat_tiles,text,button,text" {
		t.Fatalf("connected body = %v", kinds)
	}
	if d.Refresh != connectedRefreshS {
		t.Fatalf("refresh = %d", d.Refresh)
	}
	b := d.button("disconnect")
	if b == nil || b["approve"] != "manager" || b["style"] != "danger" {
		t.Fatalf("disconnect must be a danger button needing the manager PIN: %v", b)
	}
	if d.button("start") != nil {
		t.Fatalf("no Reconnect while healthy")
	}
}

func TestChipMapping(t *testing.T) {
	exp := time.Unix(testNow, 0).Add(30 * time.Minute)
	cases := []struct {
		name   string
		status string
		chip   string
		recon  bool
	}{
		{"held ok", connectedStatus(true, exp, ""), "ok", false},
		{"held but offline", connectedStatus(true, exp, "offline"), "offline", false},
		{"nothing held, pull fails", connectedStatus(false, time.Time{}, "other"), "attention", false},
		{"refused by the cloud", connectedStatus(true, exp, "refused"), "attention", true},
		{"nothing held yet", connectedStatus(false, time.Time{}, ""), "loading", false},
	}
	for _, c := range cases {
		r := newRig(t)
		r.h.say("status", c.status)
		d := r.view()
		if !d.hasKey("payment_stripe.connect.chip." + c.chip) {
			t.Errorf("%s: want chip %s: %s", c.name, c.chip, d.Raw)
		}
		if (d.button("start") != nil) != c.recon {
			t.Errorf("%s: reconnect shown = %v, want %v", c.name, d.button("start") != nil, c.recon)
		}
		if d.has("minutes_left") {
			t.Errorf("%s: minutes left must not be shown", c.name)
		}
	}
}

// ---- start ----

func TestStart_WithoutApprovalIsRefusedAndNothingIsSent(t *testing.T) {
	r := newRig(t)
	r.h.say("status", statusOff).say("start", startOK())
	d := r.act("start", false)
	if r.h.count("start") != 0 {
		t.Fatalf("start sent without the manager's approval")
	}
	if d.notice() != "not_approved" {
		t.Fatalf("notice = %q: %s", d.notice(), d.Raw)
	}
}

func TestStart_ApprovedShowsQRAndRefreshesAndKeepsFlowIDInStorage(t *testing.T) {
	r := newRig(t)
	r.h.say("start", startOK()).say("status", statusWait)
	d := r.act("start", true)
	if r.h.last("start") != `{}` {
		t.Fatalf("start body %s", r.h.last("start"))
	}
	qr := d.find("qr")
	if len(qr) != 1 || qr[0]["data"] != testInstall {
		t.Fatalf("QR must carry exactly the install link: %s", d.Raw)
	}
	if d.Refresh != waitingRefreshS {
		t.Fatalf("refresh = %d", d.Refresh)
	}
	if d.button("cancel") == nil || d.button("cancel")["approve"] != nil {
		t.Fatalf("cancel must exist and need no PIN: %v", d.button("cancel"))
	}
	if !d.hasKey("payment_stripe.connect.connecting") {
		t.Fatalf("waiting text missing")
	}
	if !strings.Contains(r.kv.get(connectStateKey), `"flow_id":"flow_1"`) {
		t.Fatalf("flow id not kept: %q", r.kv.get(connectStateKey))
	}
}

func TestWaiting_ShowsTheLinkUnderTheQRAndTheSameURLAsText(t *testing.T) {
	r := newRig(t)
	r.h.say("start", startOK()).say("status", statusWait)
	for _, d := range []viewDoc{r.act("start", true), r.view()} {
		qr, links := d.find("qr"), d.find("link")
		if len(qr) != 1 || len(links) != 1 {
			t.Fatalf("want one QR and one link: %s", d.Raw)
		}
		if links[0]["href"] != testInstall || links[0]["href"] != qr[0]["data"] {
			t.Fatalf("the link must equal the QR data: %v vs %v", links[0]["href"], qr[0]["data"])
		}
		if !d.hasKey("payment_stripe.connect.scan_or_open") {
			t.Fatalf("the 'scan with a phone, or open the link here' line is missing")
		}
		// order: line, QR, button, then the Cancel button last
		var order []string
		for _, c := range d.Components {
			order = append(order, fmt.Sprint(c["type"]))
		}
		qi, li := indexOf(order, "qr"), indexOf(order, "link")
		if !(qi >= 0 && li == qi+1) {
			t.Fatalf("the link must come right under the QR: %v", order)
		}
		if d.button("cancel") == nil {
			t.Fatalf("cancel missing")
		}
	}
}

func indexOf(s []string, v string) int {
	for i, x := range s {
		if x == v {
			return i
		}
	}
	return -1
}

func TestConfirmStep_HasNoLinkOrQR(t *testing.T) {
	r := newRig(t)
	startToConfirm(r)
	if d := r.view(); len(d.find("link")) != 0 || len(d.find("qr")) != 0 {
		t.Fatalf("the link is only for the waiting step")
	}
}

func TestStart_RefreshAsksStatusWithTheFlowAndKeepsTheSameDocument(t *testing.T) {
	r := newRig(t)
	r.h.say("start", startOK()).say("status", statusWait)
	first := r.act("start", true)
	second := r.view()
	if r.h.last("status") != `{"flow_id":"flow_1"}` {
		t.Fatalf("status body %s", r.h.last("status"))
	}
	if string(first.Raw) != string(second.Raw) {
		t.Fatalf("a refresh with nothing new must answer the byte-identical document (the till then answers 204)\n%s\n%s", first.Raw, second.Raw)
	}
}

func TestStart_RefusesAnInstallLinkThatIsNotStripe(t *testing.T) {
	bad := []string{
		"http://marketplace.stripe.com/x",
		"https://evil.example.com/x",
		"https://stripe.com.evil.example/x",
		"https://evilstripe.com/x",
		"https://127.0.0.1:18095/install",
		"https://localhost/x",
		"https://user@marketplace.stripe.com/x",
		"https://marketplace.stripe.com:8443/x",
		"javascript:alert(1)",
		"https:///x",
		"",
		"https://marketplace.stripe.com/" + strings.Repeat("a", 1100),
	}
	for _, u := range bad {
		r := newRig(t)
		r.h.say("start", fmt.Sprintf(`{"flow_id":"flow_1","install_url":%q,"expires_in":600}`, u)).say("status", statusOff)
		d := r.act("start", true)
		if len(d.find("qr")) != 0 || strings.Contains(r.kv.get(connectStateKey), "flow_1") {
			t.Errorf("%q: must not draw a QR or keep a flow", u)
		}
		if d.notice() != "failed" {
			t.Errorf("%q: notice %q", u, d.notice())
		}
		if strings.Contains(string(d.Raw), "evil") {
			t.Errorf("%q: the link must never be drawn", u)
		}
		if r.h.count("cancel") != 1 {
			t.Errorf("%q: the cloud flow must be cancelled, calls=%v", u, r.h.calls)
		}
	}
}

func TestStart_AcceptsStripeHosts(t *testing.T) {
	for _, u := range []string{"https://stripe.com/x?state=a", "https://marketplace.stripe.com/oauth?state=a", "https://dashboard.stripe.com/x"} {
		if !installLinkOK(u) {
			t.Errorf("%q must be accepted", u)
		}
	}
}

func TestStart_DevFlagAllowsLoopbackFakeButStillHTTPSOnly(t *testing.T) {
	devInstallHosts = true
	t.Cleanup(func() { devInstallHosts = devInstallBuild })
	if !installLinkOK("https://127.0.0.1:18095/install?state=a") {
		t.Fatalf("the dev flag must allow the local fake")
	}
	if installLinkOK("http://127.0.0.1:18095/install") {
		t.Fatalf("plain http is never allowed, dev or not")
	}
	if installLinkOK("https://u@127.0.0.1/x") {
		t.Fatalf("user info is never allowed")
	}
}

func TestStart_ProductionBuildHasNoDevFlag(t *testing.T) {
	if devInstallBuild {
		t.Fatalf("a normal build must not carry the dev install-host override (build tag devinstall)")
	}
}

func TestStart_ErrorsAreNamed(t *testing.T) {
	cases := map[string]string{
		"device_role_forbidden": "role",
		"http_403":              "role",
		"http_429":              "limit",
		"offline":               "offline",
		"http_503":              "offline",
		"http_500":              "offline",
		"not_enrolled":          "not_enrolled",
		"insecure_endpoint":     "failed",
		"save_failed":           "failed",
		"http_400":              "failed",
		"bad_request":           "failed",
		"response_too_large":    "failed",
	}
	for code, want := range cases {
		r := newRig(t)
		r.h.say("start", errAns(code)).say("status", statusOff)
		d := r.act("start", true)
		if d.notice() != want {
			t.Errorf("start error %q: notice %q, want %q", code, d.notice(), want)
		}
		if d.button("start") == nil {
			t.Errorf("start error %q: Connect must stay available", code)
		}
	}
}

func TestStart_HostRefusal_IsTheRoleNotice(t *testing.T) {
	r := newRig(t)
	r.h.rc["start"] = -2
	r.h.say("status", statusOff)
	if d := r.act("start", true); d.notice() != "role" {
		t.Fatalf("notice %q", d.notice())
	}
}

// ---- waiting -> confirm ----

func TestWaitingThenConfirmShowsAccountAndLast4(t *testing.T) {
	r := newRig(t)
	r.h.say("start", startOK()).say("status", statusWait, statusConf)
	r.act("start", true)
	d := r.view()
	if d.button("confirm") == nil {
		t.Fatalf("confirm button missing: %s", d.Raw)
	}
	if !d.has("Cafe Ltd") || !d.has("ab12") {
		t.Fatalf("account name and last 4 must be drawn: %s", d.Raw)
	}
	if !d.hasKey("payment_stripe.connect.confirm_title_test") {
		t.Fatalf("test-mode title missing")
	}
	b := d.button("confirm")
	if b["approve"] != "manager" {
		t.Fatalf("confirm needs the manager PIN")
	}
	ctx, _ := b["approve_context"].([]any)
	if len(ctx) != 2 || !strings.Contains(fmt.Sprint(ctx), "Cafe Ltd") || !strings.Contains(fmt.Sprint(ctx), "ab12") {
		t.Fatalf("the PIN dialog must say which account is approved: %v", ctx)
	}
	if d.button("cancel") == nil {
		t.Fatalf("cancel missing at confirm")
	}
	if len(d.find("qr")) != 0 {
		t.Fatalf("the QR must be gone at the confirm step")
	}
}

func TestExchangingShowsWaitingNotFailed(t *testing.T) {
	r := newRig(t)
	r.h.say("start", startOK()).say("status", `{"state":"exchanging"}`)
	r.act("start", true)
	d := r.view()
	if d.notice() != "" || !d.hasKey("payment_stripe.connect.connecting") || len(d.find("qr")) != 1 {
		t.Fatalf("exchanging must look like waiting: %s", d.Raw)
	}
}

func TestConfirmTitleLiveAndUnknownMode(t *testing.T) {
	for mode, key := range map[string]string{"live": "confirm_title_live", "": "confirm_title"} {
		r := newRig(t)
		r.h.say("start", startOK()).say("status", fmt.Sprintf(`{"state":"pending_confirm","account_label":"Cafe Ltd","account_suffix":"ab12","mode":%q}`, mode))
		r.act("start", true)
		if d := r.view(); !d.hasKey("payment_stripe.connect." + key) {
			t.Errorf("mode %q: want %s: %s", mode, key, d.Raw)
		}
	}
}

func TestConfirmScreenSaysTheTypedKeyWillBeReplaced(t *testing.T) {
	r := newRig(t)
	r.h.ownKey = true
	r.h.say("start", startOK()).say("status", statusConf)
	r.act("start", true)
	if d := r.view(); !d.hasKey("payment_stripe.connect.replaces_key") {
		t.Fatalf("typed-key notice missing")
	}
	r2 := newRig(t)
	r2.h.say("start", startOK()).say("status", statusConf)
	r2.act("start", true)
	if d := r2.view(); d.hasKey("payment_stripe.connect.replaces_key") {
		t.Fatalf("typed-key notice shown with no key")
	}
}

func TestWaiting_CloudUnreachableKeepsTheQRAndSaysOffline(t *testing.T) {
	r := newRig(t)
	r.h.say("start", startOK()).say("status", errAns("offline"))
	r.act("start", true)
	d := r.view()
	if len(d.find("qr")) != 1 || !d.hasKey("payment_stripe.connect.offline_retry") {
		t.Fatalf("offline while waiting must keep the QR with an inline note: %s", d.Raw)
	}
	if d.Refresh == 0 {
		t.Fatalf("must keep refreshing")
	}
}

func TestConfirmStage_CloudBlipKeepsTheAccountAndHidesConfirm(t *testing.T) {
	r := newRig(t)
	r.h.say("start", startOK()).say("status", statusConf, errAns("offline"))
	r.act("start", true)
	r.view() // pending_confirm drawn
	d := r.view()
	if !d.has("Cafe Ltd") || !d.has("ab12") {
		t.Fatalf("a blip must not blank the account: %s", d.Raw)
	}
	if d.button("confirm") != nil {
		t.Fatalf("Confirm must be off while the cloud is unreachable")
	}
	if !d.hasKey("payment_stripe.connect.offline_retry") || d.button("cancel") == nil {
		t.Fatalf("offline note / cancel missing")
	}
	if d.Refresh != slowRefreshS {
		t.Fatalf("refresh %d, want slow %d", d.Refresh, slowRefreshS)
	}
}

func TestStatus_ForbiddenEndsTheFlowWithTheRoleNotice(t *testing.T) {
	for _, code := range []string{"http_403", "http_404", "device_role_forbidden"} {
		r := newRig(t)
		r.h.say("start", startOK()).say("status", errAns(code))
		r.act("start", true)
		r.h.say("status", errAns(code))
		d := r.view()
		if d.notice() != "role" || strings.Contains(r.kv.get(connectStateKey), "flow_1") {
			t.Errorf("%s: notice %q state %s", code, d.notice(), r.kv.get(connectStateKey))
		}
	}
}

func TestStatusStates_EndTheFlowWithANamedNotice(t *testing.T) {
	cases := map[string]string{
		"expired": "expired", "cancelled": "expired", "mode_mismatch": "mode_mismatch",
		"failed": "failed", "not_connected": "failed", "none": "failed", "weird": "failed",
	}
	for st, want := range cases {
		r := newRig(t)
		r.h.say("start", startOK()).say("status", fmt.Sprintf(`{"state":%q}`, st))
		r.act("start", true)
		d := r.view()
		if d.notice() != want {
			t.Errorf("state %q: notice %q, want %q", st, d.notice(), want)
		}
		if d.button("start") == nil || strings.Contains(r.kv.get(connectStateKey), "flow_1") {
			t.Errorf("state %q: flow must end and Connect return", st)
		}
	}
}

func TestWaitingPast10MinutesExpiresAndCancelsInTheCloud(t *testing.T) {
	r := newRig(t)
	r.h.say("start", startOK()).say("status", statusWait)
	r.act("start", true)
	r.now += int64((connectFlowTTL + time.Second) / time.Second)
	d := r.view()
	if d.notice() != "expired" {
		t.Fatalf("notice %q", d.notice())
	}
	if r.h.count("cancel") != 1 || r.h.last("cancel") != `{"flow_id":"flow_1"}` {
		t.Fatalf("cloud flow not cancelled: %v", r.h.calls)
	}
}

// ---- confirm ----

func startToConfirm(r *rig) {
	r.h.say("start", startOK()).say("status", statusConf)
	r.act("start", true)
	r.view()
}

func TestConfirm_WithoutApprovalIsRefused(t *testing.T) {
	r := newRig(t)
	startToConfirm(r)
	d := r.act("confirm", false)
	if r.h.count("confirm") != 0 || d.notice() != "not_approved" {
		t.Fatalf("confirm without approval: calls=%v notice=%q", r.h.calls, d.notice())
	}
}

func TestConfirm_ApprovedConnectsAndShowsConnected(t *testing.T) {
	r := newRig(t)
	startToConfirm(r)
	r.h.say("confirm", confirmOK).say("status", connectedStatus(true, time.Unix(r.now, 0).Add(time.Hour), ""))
	d := r.act("confirm", true)
	if r.h.last("confirm") != `{"flow_id":"flow_1","has_own_key":false}` {
		t.Fatalf("confirm body %s", r.h.last("confirm"))
	}
	if !d.hasKey("payment_stripe.connect.connected_test") || d.notice() != "" {
		t.Fatalf("not connected: %s", d.Raw)
	}
	if len(r.h.secretSet) != 0 {
		t.Fatalf("no typed key, nothing to delete: %v", r.h.secretSet)
	}
	if strings.Contains(r.kv.get(connectStateKey), "flow_1") {
		t.Fatalf("flow must end")
	}
}

func TestConfirm_SwitchFromTypedKeyDeletesItThroughSecretSet(t *testing.T) {
	r := newRig(t)
	r.h.ownKey = true
	startToConfirm(r)
	r.h.say("confirm", `{"account_label":"Cafe Ltd","account_suffix":"ab12","mode":"test","livemode":false,"replaced_source":"key"}`).
		say("status", connectedStatus(true, time.Unix(r.now, 0).Add(time.Hour), ""))
	d := r.act("confirm", true)
	if r.h.last("confirm") != `{"flow_id":"flow_1","has_own_key":true}` {
		t.Fatalf("confirm must tell core a typed key exists: %s", r.h.last("confirm"))
	}
	if len(r.h.secretSet) != 1 || r.h.secretSet[0] != "stripe_secret_key=" {
		t.Fatalf("typed key must be deleted with secret_set(stripe_secret_key, empty): %v", r.h.secretSet)
	}
	if d.notice() != "" || !d.hasKey("payment_stripe.connect.connected_test") {
		t.Fatalf("connected is the status line, not a second notice: %s", d.Raw)
	}
}

func TestConfirm_TypedKeyNotDeletedWhenCoreDidNotReplaceIt(t *testing.T) {
	r := newRig(t)
	r.h.ownKey = true
	startToConfirm(r)
	r.h.say("confirm", confirmOK).say("status", connectedStatus(true, time.Unix(r.now, 0).Add(time.Hour), ""))
	r.act("confirm", true)
	if len(r.h.secretSet) != 0 {
		t.Fatalf("deleted a key core did not report as replaced: %v", r.h.secretSet)
	}
}

func TestConfirm_KeyDeleteFailureIsSaidNotHidden(t *testing.T) {
	r := newRig(t)
	r.h.ownKey = true
	r.h.secretRC = -2
	startToConfirm(r)
	r.h.say("confirm", `{"account_label":"Cafe Ltd","account_suffix":"ab12","mode":"test","livemode":false,"replaced_source":"key"}`).
		say("status", connectedStatus(true, time.Unix(r.now, 0).Add(time.Hour), ""))
	d := r.act("confirm", true)
	if d.notice() != "key_not_deleted" || !d.hasKey("payment_stripe.connect.connected_test") {
		t.Fatalf("still connected, but say the typed key stays: %s", d.Raw)
	}
}

func TestConfirm_Conflict_CancelsPendingGrantAndOffersDisconnectExisting(t *testing.T) {
	r := newRig(t)
	startToConfirm(r)
	r.h.say("confirm", errAns("account_already_connected")).say("status", statusOff)
	d := r.act("confirm", true)
	if d.notice() != "conflict" {
		t.Fatalf("notice %q: %s", d.notice(), d.Raw)
	}
	if r.h.count("cancel") != 1 {
		t.Fatalf("pending grant must be dropped in the cloud: %v", r.h.calls)
	}
	b := d.button("disconnect")
	if b == nil || b["approve"] != "manager" {
		t.Fatalf("Disconnect the existing connection (manager PIN) must be offered: %s", d.Raw)
	}
	if d.button("start") == nil {
		t.Fatalf("Connect must stay")
	}
}

func TestConfirm_ModeMismatchAndExpired(t *testing.T) {
	r := newRig(t)
	startToConfirm(r)
	r.h.say("confirm", errAns("mode_mismatch")).say("status", statusOff)
	if d := r.act("confirm", true); d.notice() != "mode_mismatch" || r.h.count("cancel") != 1 {
		t.Fatalf("mismatch: %q cancels=%d", d.notice(), r.h.count("cancel"))
	}
	r2 := newRig(t)
	startToConfirm(r2)
	r2.h.say("confirm", errAns("http_410")).say("status", statusOff)
	if d := r2.act("confirm", true); d.notice() != "expired" || r2.h.count("cancel") != 0 {
		t.Fatalf("expired: %q cancels=%d (the grant is already gone)", d.notice(), r2.h.count("cancel"))
	}
}

func TestConfirm_LostAnswerKeepsTheFlowAndTheNextStatusAdoptsTheConnection(t *testing.T) {
	r := newRig(t)
	r.h.ownKey = true
	startToConfirm(r)
	r.h.say("confirm", errAns("offline")).say("status", errAns("offline"))
	d := r.act("confirm", true)
	if d.notice() != "offline" || !strings.Contains(r.kv.get(connectStateKey), "flow_1") {
		t.Fatalf("an offline confirm keeps the flow: notice %q", d.notice())
	}
	// the cloud did connect: status of this flow says connected
	r.h.say("status", `{"state":"connected","account_label":"Cafe Ltd","account_suffix":"ab12","mode":"test","credential_source":"app","health":{"held":true,"expires_at":"`+time.Unix(r.now, 0).Add(time.Hour).UTC().Format(time.RFC3339)+`","mode":"test","account_label":"Cafe Ltd"}}`)
	d = r.view()
	if !d.hasKey("payment_stripe.connect.connected_test") || d.notice() != "" {
		t.Fatalf("recovery must show connected: %s", d.Raw)
	}
	if strings.Contains(r.kv.get(connectStateKey), "flow_1") {
		t.Fatalf("flow must end after recovery")
	}
	if len(r.h.secretSet) != 1 || r.h.secretSet[0] != "stripe_secret_key=" {
		t.Fatalf("recovery must also delete the typed key: %v", r.h.secretSet)
	}
}

// ---- cancel / disconnect ----

func TestCancel_EndsOnlyThePendingFlowWithoutAnyPIN(t *testing.T) {
	r := newRig(t)
	r.h.say("start", startOK()).say("status", statusWait)
	r.act("start", true)
	r.h.say("cancel", `{}`).say("status", statusOff)
	d := r.act("cancel", false)
	if r.h.last("cancel") != `{"flow_id":"flow_1"}` || r.h.count("disconnect") != 0 {
		t.Fatalf("cancel calls: %v", r.h.calls)
	}
	if d.button("start") == nil || len(d.find("qr")) != 0 {
		t.Fatalf("back to the start screen: %s", d.Raw)
	}
	if strings.Contains(r.kv.get(connectStateKey), "flow_1") {
		t.Fatalf("flow must be forgotten")
	}
}

func TestCancel_CloudFailureStillEndsTheFlowLocally(t *testing.T) {
	r := newRig(t)
	r.h.say("start", startOK()).say("status", statusWait)
	r.act("start", true)
	r.h.say("cancel", errAns("offline")).say("status", statusOff)
	d := r.act("cancel", false)
	if d.button("start") == nil || strings.Contains(r.kv.get(connectStateKey), "flow_1") {
		t.Fatalf("a failed cancel must not trap the operator in the flow")
	}
}

func TestDisconnect_NeedsApprovalThenSendsTypedKeyFlag(t *testing.T) {
	r := newRig(t)
	r.h.say("status", connectedStatus(true, time.Unix(r.now, 0).Add(time.Hour), ""))
	d := r.act("disconnect", false)
	if r.h.count("disconnect") != 0 || d.notice() != "not_approved" {
		t.Fatalf("disconnect without approval: %v %q", r.h.calls, d.notice())
	}
	r.h.ownKey = true
	r.h.say("disconnect", `{"credential_source":"key"}`).say("status", statusOff)
	d = r.act("disconnect", true)
	if r.h.last("disconnect") != `{"has_own_key":true}` {
		t.Fatalf("body %s", r.h.last("disconnect"))
	}
	if d.notice() != "" || !d.hasKey("payment_stripe.connect.not_connected") || d.button("start") == nil {
		t.Fatalf("after disconnect: %s", d.Raw)
	}
}

func TestDisconnect_FailureChangesNothingAndSaysSo(t *testing.T) {
	for _, code := range []string{"offline", "http_400", "http_404", "save_failed"} {
		r := newRig(t)
		r.h.say("disconnect", errAns(code)).say("status", connectedStatus(true, time.Unix(r.now, 0).Add(time.Hour), ""))
		d := r.act("disconnect", true)
		want := "disconnect_failed"
		if code == "offline" {
			want = "offline"
		}
		if d.notice() != want {
			t.Errorf("%s: notice %q, want %q", code, d.notice(), want)
		}
		if d.button("disconnect") == nil {
			t.Errorf("%s: still connected, Disconnect must remain", code)
		}
	}
}

// ---- notices, safety ----

func TestNoticeStaysAcrossRefreshesForAMinuteThenGoes(t *testing.T) {
	r := newRig(t)
	r.h.say("start", errAns("offline")).say("status", statusOff)
	r.act("start", true)
	if d := r.view(); d.notice() != "offline" {
		t.Fatalf("notice must survive the next ask, got %q", d.notice())
	}
	r.now += noticeTTLs + 1
	if d := r.view(); d.notice() != "" {
		t.Fatalf("notice must go after %ds, got %q", noticeTTLs, d.notice())
	}
}

func TestUnknownAction_IsRefusedWithoutAnyHostCall(t *testing.T) {
	r := newRig(t)
	r.h.say("status", statusOff)
	d := r.act("rm_rf", true)
	if len(r.h.calls) != 1 || r.h.calls[0].op != "status" {
		t.Fatalf("calls: %v", r.h.calls)
	}
	if d.notice() != "failed" {
		t.Fatalf("notice %q", d.notice())
	}
}

func TestOtherViewIsNotAnswered(t *testing.T) {
	r := newRig(t)
	out := r.ctx().answer(parseUIEvent([]byte(`{"type":"ui.view.ask","payload":{"view":"somebody.else"}}`)))
	if len(r.h.calls) != 0 || !strings.Contains(string(out), `"components":[]`) {
		t.Fatalf("a foreign view must get an empty document and no host call: %s", out)
	}
}

func TestNoSecretInStorageOrAnswers(t *testing.T) {
	r := newRig(t)
	// A status answer that (wrongly) carried a token must never be echoed.
	r.h.say("start", startOK()).say("status", `{"state":"pending_confirm","account_label":"Cafe","account_suffix":"ab12","mode":"test","token":"app_tok_SECRET","host_credential":"sk_live_SECRET"}`)
	r.act("start", true)
	d := r.view()
	for _, s := range []string{string(d.Raw), r.kv.get(connectStateKey)} {
		if strings.Contains(s, "SECRET") && !strings.Contains(s, "STATESECRET") {
			t.Fatalf("secret leaked: %s", s)
		}
		if strings.Contains(s, "app_tok") || strings.Contains(s, "sk_live") {
			t.Fatalf("secret leaked: %s", s)
		}
	}
}

func TestStoredFlowIsOneBoundedKey(t *testing.T) {
	r := newRig(t)
	r.h.say("start", startOK()).say("status", statusConf)
	r.act("start", true)
	r.view()
	if len(r.kv) != 1 {
		t.Fatalf("expected exactly one storage key, got %d", len(r.kv))
	}
	if len(r.kv.get(connectStateKey)) > 4096 {
		t.Fatalf("state too large: %d", len(r.kv.get(connectStateKey)))
	}
}

func TestInstallLinkIsNotKeptOnceTheFlowEnds(t *testing.T) {
	r := newRig(t)
	r.h.say("start", startOK()).say("status", statusWait)
	r.act("start", true)
	r.h.say("cancel", `{}`).say("status", statusOff)
	r.act("cancel", false)
	if strings.Contains(r.kv.get(connectStateKey), "STATESECRET") {
		t.Fatalf("install link kept after the flow ended: %s", r.kv.get(connectStateKey))
	}
}

func TestAccountNameIsAlwaysALiteralNeverAKey(t *testing.T) {
	r := newRig(t)
	r.h.say("start", startOK()).say("status", `{"state":"pending_confirm","account_label":"payment_stripe.connect.waiting","account_suffix":"ab12","mode":"test"}`)
	r.act("start", true)
	d := r.view()
	if !d.has(`"value":"payment_stripe.connect.waiting"`) {
		t.Fatalf("a name that looks like a key must be a plain tile value (never resolved): %s", d.Raw)
	}
}

// ---- manifest, locales, docs ----

type manifestFile struct {
	Version       string   `json:"version"`
	MinPOS        string   `json:"min_pos_version"`
	CanonicalType string   `json:"canonical_type"`
	Permissions   []string `json:"permissions"`
	Hooks         []struct {
		Event  string `json:"event"`
		Action string `json:"action"`
	} `json:"hooks"`
	Entries []map[string]any `json:"entries"`
}

func TestManifestDeclaresTheSetupPanel(t *testing.T) {
	var m manifestFile
	readJSON(t, "../manifest.json", &m)
	if m.Version != "1.13.0" {
		t.Fatalf("version %s", m.Version)
	}
	if m.CanonicalType != "payment" {
		t.Fatalf("the slot is refused unless canonical_type is payment")
	}
	for _, p := range []string{"ui:slot:payments.providers", "secret:write", "net:payment_broker", "events:receive", "storage"} {
		found := false
		for _, q := range m.Permissions {
			found = found || p == q
		}
		if !found {
			t.Errorf("permission %s missing", p)
		}
	}
	for _, ev := range []string{"ui.view.ask", "ui.action.ask"} {
		found := false
		for _, h := range m.Hooks {
			found = found || h.Event == ev
		}
		if !found {
			t.Errorf("hook %s missing", ev)
		}
	}
	var setup map[string]any
	for _, e := range m.Entries {
		if e["key"] == "setup" {
			setup = e
		}
	}
	if setup == nil {
		t.Fatal("setup entry missing")
	}
	want := map[string]any{"type": "page", "route": "/plugin/com.universaltill.payment-stripe/setup", "view": connectView, "slot": "payments.providers", "label": "payment_stripe.connect.title"}
	for k, v := range want {
		if setup[k] != v {
			t.Errorf("setup entry %s = %v, want %v", k, setup[k], v)
		}
	}
	if m.MinPOS != minPOSForSetupSlot {
		t.Errorf("min_pos_version %s, want %s", m.MinPOS, minPOSForSetupSlot)
	}
	if enLocale["payment_stripe.connect.title"] == "" {
		t.Errorf("entry label key has no text")
	}
}

func TestManifest_PaymentEntryDeclaresConnectAndSourceSettingIsPlain(t *testing.T) {
	var m struct {
		Entries []struct {
			Type   string         `json:"type"`
			Key    string         `json:"key"`
			Config map[string]any `json:"config"`
		} `json:"entries"`
		Settings []struct {
			Key   string `json:"key"`
			Type  string `json:"type"`
			Label string `json:"label"`
			Help  string `json:"help"`
		} `json:"settings"`
	}
	readJSON(t, "../manifest.json", &m)
	ok := false
	for _, e := range m.Entries {
		if e.Type == "payment" && e.Key == connectProvider {
			c, _ := e.Config["connect"].(map[string]any)
			ok = c["source_setting"] == "credential_source" && len(c) == 1
		}
	}
	if !ok {
		t.Fatalf(`payment entry %q needs config {"connect":{"source_setting":"credential_source"}}`, connectProvider)
	}
	found := false
	for _, s := range m.Settings {
		if s.Key == "credential_source" {
			found = true
			if s.Type == "secret" || enLocale[s.Label] == "" || enLocale[s.Help] == "" {
				t.Fatalf("credential_source must be a plain setting with label and help: %+v", s)
			}
		}
	}
	if !found {
		t.Fatal("credential_source setting not declared")
	}
}

func TestStatusLineIsFirstInEveryState(t *testing.T) {
	first := func(d viewDoc) string {
		if len(d.Components) == 0 {
			t.Fatalf("empty document")
		}
		typ, _ := d.Components[0]["type"].(string)
		return typ
	}
	ok := func(typ string) bool { return typ == "notice" || typ == "text" || typ == "heading" }
	exp := time.Unix(testNow, 0).Add(time.Hour)
	docs := map[string]func() viewDoc{
		"off": func() viewDoc { r := newRig(t); r.h.say("status", statusOff); return r.view() },
		"connected": func() viewDoc {
			r := newRig(t)
			r.h.say("status", connectedStatus(true, exp, ""))
			return r.view()
		},
		"waiting": func() viewDoc { r := newRig(t); r.h.say("start", startOK()); return r.act("start", true) },
		"confirm": func() viewDoc { r := newRig(t); startToConfirm(r); return r.view() },
		"notice": func() viewDoc {
			r := newRig(t)
			r.h.say("start", errAns("offline")).say("status", statusOff)
			return r.act("start", true)
		},
	}
	for name, f := range docs {
		if typ := first(f()); !ok(typ) {
			t.Errorf("%s: first component is %s, must be notice/text/heading (the collapsed card's status line)", name, typ)
		}
	}
}

func TestManifest_DeclaresLinkHostsThatMatchTheInstallLinkRule(t *testing.T) {
	var m struct {
		LinkHosts []string `json:"link_hosts"`
	}
	readJSON(t, "../manifest.json", &m)
	if len(m.LinkHosts) == 0 || len(m.LinkHosts) > 8 {
		t.Fatalf("link_hosts = %v", m.LinkHosts)
	}
	got := strings.Join(m.LinkHosts, ",")
	if got != "stripe.com,*.stripe.com" {
		t.Fatalf("link_hosts must be exactly the install-link rule (stripe.com and its subdomains), got %s", got)
	}
	for _, h := range m.LinkHosts {
		if h == "*" || strings.Contains(h, "/") || strings.Contains(h, ":") {
			t.Fatalf("bad link host %q", h)
		}
	}
}

func TestManifest_TypedKeyIsADeclaredSecretSetting(t *testing.T) {
	var m struct {
		Settings []struct {
			Key  string `json:"key"`
			Type string `json:"type"`
		} `json:"settings"`
	}
	readJSON(t, "../manifest.json", &m)
	for _, s := range m.Settings {
		if s.Key == secretKeySetting && s.Type == "secret" {
			return
		}
	}
	t.Fatalf("%s must be a declared secret setting, or secret_set is refused with -2", secretKeySetting)
}

func TestEveryNoticeCodeAndStateHasText(t *testing.T) {
	for _, code := range noticeCodes {
		if enLocale["payment_stripe.connect.notice."+code] == "" {
			t.Errorf("notice %s has no text", code)
		}
	}
}

func TestHelpTopicExistsAndNamesTheMainSteps(t *testing.T) {
	b, err := os.ReadFile("../docs/stripe-connect-help.md")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{"Card readers", "manager PIN", "Disconnect", "QR", "Open the link on this till"} {
		if !strings.Contains(s, want) {
			t.Errorf("help topic lacks %q", want)
		}
	}
}

// Core draws the entry label as the card heading: no state repeats it, and
// every state has one status line (a text) and no heading at all.
func TestNoStateRepeatsTheCardHeading(t *testing.T) {
	r := newRig(t)
	docs := map[string]viewDoc{"idle": r.view()}
	r.h.say("start", startOK()).say("status", statusWait)
	docs["waiting"] = r.act("start", true)
	for name, d := range docs {
		if len(d.find("heading")) != 0 {
			t.Errorf("%s has a heading that repeats the card label: %s", name, d.Raw)
		}
	}
	w := docs["waiting"]
	if !w.hasKey("payment_stripe.connect.connecting") || w.hasKey("payment_stripe.connect.waiting") || w.hasKey("payment_stripe.connect.start") {
		t.Errorf("waiting: status line 'connecting' first, no second 'waiting' line: %s", w.Raw)
	}
}
