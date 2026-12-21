package main

// "Connect Stripe from the till" (ADR-0260 amendment 2b). The screen used to
// be core's; it is this plugin's now: a page entry in the content slot
// payments.providers (Settings > Payments > Card readers) that answers
// ui.view.ask / ui.action.ask with a view document. Pure logic, untagged, so
// `go test` covers it; connect_host.go (wasip1) wires the host functions
// payment_connect and secret_set.
//
// Contract with core: ADR-0260 and core's internal/pages/provider_connect.go. The plugin
// decides what to draw; core does the cloud calls, the manager PIN
// (approve:"manager"), the credential source and the audit row.
// Nothing here ever holds a Stripe token: the install link is kept only while
// a flow waits (the QR is redrawn on every refresh) and is dropped when the
// flow ends.

import (
	"encoding/json"
	"net/url"
	"strings"
	"time"
)

const (
	connectView      = "com.universaltill.payment-stripe.setup" // the entry's view: <plugin-id>.setup
	connectProvider  = "stripe"
	connectStateKey  = "connect_flow" // ONE bounded storage key (host cap 1,024 keys, no delete)
	secretKeySetting = "stripe_secret_key"

	// connectFlowTTL: the cloud's state lives 10 minutes.
	connectFlowTTL = 10 * time.Minute
	// noticeTTLs: a message stays across refreshes this long (seconds).
	noticeTTLs = int64(60)

	waitingRefreshS   = 3
	confirmRefreshS   = 5
	slowRefreshS      = 10 // confirm stage with the cloud unreachable
	connectedRefreshS = 30

	maxInstallLink = 1024 // the till's qr component takes at most 1024 bytes

	// minPOSForSetupSlot is the first till release that carries the
	// payments.providers slot, approve and refresh (v0.43.0: the first tag
	// containing core's ProvidersSlot and payment_connect wiring).
	minPOSForSetupSlot = "0.43.0"
)

// noticeCodes are the message codes; each has payment_stripe.connect.notice.<code>.
var noticeCodes = []string{
	"expired", "conflict", "failed", "mode_mismatch", "role", "limit", "offline",
	"not_enrolled", "disconnect_failed", "connected", "disconnected", "not_approved", "key_not_deleted",
}

// devInstallHosts lets a dev build (tag devinstall) or a test draw a link that
// is not on stripe.com. https is required either way.
var devInstallHosts = devInstallBuild

// connectHost is the plugin's route to core.
type connectHost interface {
	// connect is payment_connect(provider, op, json). A negative rc is a host
	// code (-2 refused, -3 internal, -4 bad args).
	connect(provider, op string, req []byte) ([]byte, int32)
	// secretSetKey is secret_set on one of the plugin's own secret settings.
	secretSetKey(key, value string) int32
	hasOwnKey() bool
}

type connectCtx struct {
	host connectHost
	kv   kvStore
	now  func() time.Time
	// enabled is the dark gate (setting stripe_app_connect, darkgate.go).
	enabled bool
}

type uiEvent struct {
	Type     string
	View     string
	Action   string
	Approved bool // core's manager-PIN approval rode on this action
}

func parseUIEvent(raw []byte) uiEvent {
	var e struct {
		Type    string `json:"type"`
		Payload struct {
			View     string `json:"view"`
			Action   string `json:"action"`
			Approved *struct {
				By   string `json:"by"`
				Role string `json:"role"`
			} `json:"approved"`
		} `json:"payload"`
	}
	_ = json.Unmarshal(raw, &e)
	return uiEvent{Type: e.Type, View: e.Payload.View, Action: e.Payload.Action,
		Approved: e.Payload.Approved != nil && e.Payload.Approved.By != ""}
}

// connState is the one stored record. No secret: flow id, the short-lived
// install link (only while waiting), the account to show, a message.
type connState struct {
	FlowID     string `json:"flow_id,omitempty"`
	Stage      string `json:"stage,omitempty"` // waiting | confirm
	StartedAt  int64  `json:"started_at,omitempty"`
	InstallURL string `json:"install_url,omitempty"`
	Label      string `json:"label,omitempty"`
	Suffix     string `json:"suffix,omitempty"`
	Mode       string `json:"mode,omitempty"`
	Notice     string `json:"notice,omitempty"`
	NoticeAt   int64  `json:"notice_at,omitempty"`
}

func (c *connectCtx) load() connState {
	var s connState
	_ = json.Unmarshal([]byte(c.kv.get(connectStateKey)), &s)
	return s
}

func (c *connectCtx) save(s connState) {
	b, _ := json.Marshal(s)
	if err := c.kv.put(connectStateKey, b); err != nil {
		logf("connect: could not keep the flow: %v", err)
	}
}

// ---- host answers ----

// connAnswer is the union of what the ops answer. Unknown fields (a token
// that must never be there) are not read.
type connAnswer struct {
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
	FlowID           string `json:"flow_id"`
	InstallURL       string `json:"install_url"`
	State            string `json:"state"`
	AccountLabel     string `json:"account_label"`
	AccountSuffix    string `json:"account_suffix"`
	Mode             string `json:"mode"`
	ReplacedSource   string `json:"replaced_source"`
	CredentialSource string `json:"credential_source"`
	Health           struct {
		Held      bool   `json:"held"`
		ExpiresAt string `json:"expires_at"`
		Mode      string `json:"mode"`
		Label     string `json:"account_label"`
		Failure   string `json:"failure"`
	} `json:"health"`
}

// call runs one op. code is "" on success, else the error code ("refused" for
// a host refusal, "failed" for any other host code).
func (c *connectCtx) call(op string, req map[string]any) (a connAnswer, code string) {
	body, _ := json.Marshal(req)
	out, rc := c.host.connect(connectProvider, op, body)
	switch {
	case rc == -2:
		return a, "refused"
	case rc < 0:
		return a, "failed"
	}
	if json.Unmarshal(out, &a) != nil {
		return connAnswer{}, "failed"
	}
	return a, a.Error.Code
}

// noticeFor maps a broker/cloud failure code to a notice code (the old core
// connectErrNotice).
func noticeFor(code string) string {
	switch code {
	case "refused", "device_role_forbidden", "device_role_unrecorded", "http_403":
		return "role"
	case "http_429", "rate_limited":
		return "limit"
	case "account_already_connected":
		return "conflict"
	case "mode_mismatch":
		return "mode_mismatch"
	case "http_404", "http_409", "http_410":
		return "expired"
	case "offline":
		return "offline"
	case "not_enrolled":
		return "not_enrolled"
	}
	if strings.HasPrefix(code, "http_5") {
		return "offline" // the cloud is in trouble: same advice as unreachable
	}
	return "failed"
}

// installLinkOK: only a plain https link on stripe.com is ever drawn as a QR
// (a dev build or a test may allow another host, never plain http).
func installLinkOK(raw string) bool {
	if raw == "" || len(raw) > maxInstallLink || strings.ContainsAny(raw, " \t\r\n") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" {
		return false
	}
	if devInstallHosts {
		return true
	}
	if p := u.Port(); p != "" && p != "443" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "stripe.com" || strings.HasSuffix(h, ".stripe.com")
}

// ---- answering ----

type component = map[string]any

func tKey(k string) map[string]string { return map[string]string{"key": "payment_stripe.connect." + k} }
func tLit(s string) map[string]string { return map[string]string{"literal": s} }
func ck(k string) map[string]string   { return tKey(k) }
func clip4k(s string) string          { return clipRunes(strings.TrimSpace(s), 200) }
func clipRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func (c *connectCtx) answer(ev uiEvent) []byte {
	if !c.enabled || ev.View != connectView {
		return docJSON(nil, nil, 0)
	}
	st := c.load()
	if ev.Type == "ui.action.ask" {
		st = c.action(st, ev)
	}
	return c.render(st)
}

// action performs one button and returns the state to draw.
func (c *connectCtx) action(st connState, ev uiEvent) connState {
	now := c.now().Unix()
	say := func(s *connState, code string) { s.Notice, s.NoticeAt = code, now }
	switch ev.Action {
	case "start", "confirm", "disconnect":
		if !ev.Approved {
			say(&st, "not_approved")
			c.save(st)
			return st
		}
	case "cancel":
	default:
		say(&st, "failed")
		c.save(st)
		return st
	}
	switch ev.Action {
	case "start":
		st = connState{} // a new flow replaces any old display state
		a, code := c.call("start", map[string]any{})
		if code != "" {
			say(&st, noticeFor(code))
			break
		}
		if a.FlowID == "" || len(a.FlowID) > 128 {
			say(&st, "failed")
			break
		}
		if !installLinkOK(a.InstallURL) {
			logf("connect: refused an install link that is not https on stripe.com")
			c.call("cancel", map[string]any{"flow_id": a.FlowID})
			say(&st, "failed")
			break
		}
		st = connState{FlowID: a.FlowID, Stage: "waiting", StartedAt: now, InstallURL: a.InstallURL}
	case "cancel":
		if st.FlowID != "" {
			if _, code := c.call("cancel", map[string]any{"flow_id": st.FlowID}); code != "" {
				logf("connect: cancel in the cloud failed: %s", code)
			}
		}
		st = connState{}
	case "confirm":
		if st.FlowID == "" {
			say(&st, "expired")
			break
		}
		own := c.host.hasOwnKey()
		a, code := c.call("confirm", map[string]any{"flow_id": st.FlowID, "has_own_key": own})
		if code != "" {
			n := noticeFor(code)
			if n == "expired" || n == "conflict" || n == "mode_mismatch" || n == "role" {
				if n != "expired" {
					c.call("cancel", map[string]any{"flow_id": st.FlowID}) // drop the pending grant in the cloud too
				}
				st = connState{}
			}
			// offline / 5xx: the cloud may still have done it; the next status adopts it.
			say(&st, n)
			break
		}
		st = connState{}
		say(&st, "connected")
		if a.ReplacedSource == "key" && own {
			if rc := c.host.secretSetKey(secretKeySetting, ""); rc != 0 {
				logf("connect: could not delete the typed key (host code %d)", rc)
				say(&st, "key_not_deleted")
			}
		}
	case "disconnect":
		a, code := c.call("disconnect", map[string]any{"has_own_key": c.host.hasOwnKey()})
		_ = a
		if code != "" {
			n := noticeFor(code)
			if n == "failed" || n == "expired" {
				n = "disconnect_failed"
			}
			logf("connect: disconnect failed: %s", n)
			say(&st, n)
			break
		}
		st = connState{}
		say(&st, "disconnected")
	}
	c.save(st)
	return st
}

// render draws st, asking the cloud only while a flow is open.
func (c *connectCtx) render(st connState) []byte {
	if st.FlowID != "" {
		return c.renderFlow(st)
	}
	return c.renderIdle(st)
}

func (c *connectCtx) noticeComp(st connState) []component {
	if st.Notice == "" || c.now().Unix()-st.NoticeAt > noticeTTLs {
		return nil
	}
	level := "error"
	switch st.Notice {
	case "connected", "disconnected":
		return nil // the status line says it: no second line repeating it
	case "key_not_deleted":
		level = "warn"
	}
	return []component{{"type": "notice", "level": level, "text": tKey("notice." + st.Notice)}}
}

func (c *connectCtx) freshNotice(st connState) string {
	if len(c.noticeComp(st)) == 0 {
		return ""
	}
	return st.Notice
}

func btn(action, label, style string) component {
	b := component{"type": "button", "action": action, "label": tKey(label), "style": style}
	return b
}

func withApproval(b component, summary string, ctx ...string) component {
	b["approve"] = "manager"
	b["approve_summary"] = tKey(summary)
	if len(ctx) > 0 {
		var l []map[string]string
		for _, s := range ctx {
			l = append(l, tLit(s))
		}
		b["approve_context"] = l
	}
	return b
}

func (c *connectCtx) renderIdle(st connState) []byte {
	a, code := c.call("status", map[string]any{})
	if code == "refused" {
		return docJSON(nil, nil, 0) // an additional till, a kiosk or the reader app: no card
	}
	comps := c.noticeComp(st)
	if code == "" && a.CredentialSource == "app" {
		return c.connectedDoc(comps, a)
	}
	comps = append(comps,
		component{"type": "text", "text": tKey("not_connected")},
		component{"type": "text", "text": tKey("intro")},
		withApproval(btn("start", "start", "primary"), "approve_start"))
	if c.freshNotice(st) == "conflict" {
		comps = append(comps, withApproval(btn("disconnect", "disconnect_existing", "danger"), "approve_disconnect"))
	}
	comps = append(comps, component{"type": "text", "text": tKey("own_key")})
	return docJSON(nil, comps, 0)
}

func parseExpiry(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

func (c *connectCtx) connectedDoc(comps []component, a connAnswer) []byte {
	mode := a.Health.Mode
	title := "connected"
	if mode == "test" || mode == "live" {
		title = "connected_" + mode
	}
	comps = append(comps, component{"type": "text", "text": tKey(title)}) // the status line
	if l := clip4k(a.Health.Label); l != "" {
		comps = append(comps, tiles(tile("account", l)))
	}
	h := a.Health
	chip, reconnect := "loading", false
	mins := 0
	if exp := parseExpiry(h.ExpiresAt); h.Held && !exp.IsZero() {
		if d := exp.Sub(c.now()); d > 0 {
			mins = int((d + time.Minute - 1) / time.Minute)
		}
	}
	switch {
	case h.Failure == "refused":
		chip, reconnect = "attention", true // held or not, the cloud no longer accepts this till
	case h.Held && h.Failure == "":
		chip = "ok"
	case h.Held:
		chip = "offline"
		if mins == 0 {
			chip = "offline_none"
		}
	case h.Failure != "":
		chip = "attention" // nothing held and the pull fails: card sales decline
	}
	comps = append(comps, component{"type": "text", "text": tKey("chip." + chip)})
	if reconnect {
		comps = append(comps, withApproval(btn("start", "reconnect", "secondary"), "approve_start"))
	}
	comps = append(comps,
		withApproval(btn("disconnect", "disconnect", "danger"), "approve_disconnect"),
		component{"type": "text", "text": tKey("disconnect_help")})
	return docJSON(nil, comps, connectedRefreshS)
}

func tile(label string, v any) map[string]any {
	return map[string]any{"label": tKey(label), "value": v}
}

func tiles(ts ...map[string]any) component { return component{"type": "stat_tiles", "tiles": ts} }

func (c *connectCtx) endFlow(st connState, notice string, cancelInCloud bool) connState {
	if cancelInCloud {
		if _, code := c.call("cancel", map[string]any{"flow_id": st.FlowID}); code != "" {
			logf("connect: cancel in the cloud failed: %s", code)
		}
	}
	n := connState{Notice: notice, NoticeAt: c.now().Unix()}
	c.save(n)
	return n
}

func (c *connectCtx) renderFlow(st connState) []byte {
	now := c.now()
	if st.Stage == "waiting" && now.Sub(time.Unix(st.StartedAt, 0)) > connectFlowTTL {
		return c.renderIdle(c.endFlow(st, "expired", true))
	}
	a, code := c.call("status", map[string]any{"flow_id": st.FlowID})
	if code != "" {
		n := noticeFor(code)
		if n == "role" || code == "http_404" {
			return c.renderIdle(c.endFlow(st, "role", false))
		}
		// Offline, slow or refused: keep the last screen, say so, keep polling.
		return c.flowDoc(st, true)
	}
	switch a.State {
	case "waiting", "exchanging": // exchanging: the cloud is finishing the grant
		return c.flowDoc(connStage(st, "waiting"), false)
	case "pending_confirm":
		st.Stage, st.InstallURL = "confirm", "" // the QR has done its job
		st.Label, st.Suffix, st.Mode = clip4k(a.AccountLabel), clipRunes(strings.TrimSpace(a.AccountSuffix), 8), a.Mode
		if st.Mode != "test" && st.Mode != "live" {
			st.Mode = ""
		}
		c.save(st)
		return c.flowDoc(st, false)
	case "connected":
		// The cloud holds the connection of THIS flow (the answer of our
		// manager-PIN-gated confirm was lost). Core already switched the source.
		if c.host.hasOwnKey() {
			if rc := c.host.secretSetKey(secretKeySetting, ""); rc != 0 {
				logf("connect: could not delete the typed key (host code %d)", rc)
			}
		}
		return c.renderIdle(c.endFlow(st, "connected", false))
	case "expired", "cancelled":
		return c.renderIdle(c.endFlow(st, "expired", false))
	case "mode_mismatch":
		return c.renderIdle(c.endFlow(st, "mode_mismatch", false))
	default: // failed, not_connected, none, unknown
		return c.renderIdle(c.endFlow(st, "failed", false))
	}
}

func connStage(st connState, stage string) connState { st.Stage = stage; return st }

func (c *connectCtx) flowDoc(st connState, offline bool) []byte {
	comps := c.noticeComp(st)
	var refresh int
	if st.Stage == "confirm" {
		refresh = confirmRefreshS
		title := "confirm_title"
		if st.Mode == "test" || st.Mode == "live" {
			title += "_" + st.Mode
		}
		comps = append(comps, component{"type": "text", "text": tKey(title)}) // the status line
		ts := []map[string]any{tile("account", st.Label)}
		if st.Suffix != "" {
			ts = append(ts, tile("account_ending", st.Suffix))
		}
		comps = append(comps, tiles(ts...))
		if c.host.hasOwnKey() {
			comps = append(comps, component{"type": "notice", "level": "warn", "text": tKey("replaces_key")})
		}
		comps = append(comps, component{"type": "text", "text": tKey("confirm_print")})
		if offline {
			refresh = slowRefreshS
			comps = append(comps, component{"type": "text", "text": tKey("offline_retry")})
		} else {
			ctx := []string{st.Label}
			if st.Suffix != "" {
				ctx = append(ctx, "…"+st.Suffix)
			}
			comps = append(comps, withApproval(btn("confirm", "confirm", "primary"), "approve_confirm", ctx...))
		}
		comps = append(comps, btn("cancel", "cancel", "secondary"))
		return docJSON(nil, comps, refresh)
	}
	refresh = waitingRefreshS
	comps = append(comps,
		component{"type": "text", "text": tKey("connecting")}, // the status line
		component{"type": "text", "text": tKey("scan_or_open")})
	if st.InstallURL != "" && installLinkOK(st.InstallURL) {
		// The QR for a phone, and the same link for this till's own browser
		// (core draws the button and the full URL as text; link_hosts in the manifest allows the host).
		comps = append(comps,
			component{"type": "qr", "data": st.InstallURL, "label": tKey("qr_label")},
			component{"type": "link", "href": st.InstallURL, "label": tKey("open_link")})
	}
	if offline {
		comps = append(comps, component{"type": "text", "text": tKey("offline_retry")})
	}
	comps = append(comps, btn("cancel", "cancel", "secondary"))
	return docJSON(nil, comps, refresh)
}

// docJSON encodes {"document": {...}}. components nil = an empty list, which
// hides the card.
func docJSON(title any, comps []component, refresh int) []byte {
	if comps == nil {
		comps = []component{}
	}
	d := map[string]any{"version": 1, "components": comps}
	if title != nil && len(comps) > 0 { // unused: core draws the entry label as the card heading
		d["title"] = title
	}
	if refresh > 0 && len(comps) > 0 {
		d["refresh"] = map[string]int{"every_s": refresh}
	}
	b, _ := json.Marshal(map[string]any{"document": d})
	return b
}
