package main

import (
	"strings"
	"testing"
	"time"
)

func TestResolveKeyPrefersValidHostCredential(t *testing.T) {
	// A host token has no sk_/rk_ prefix: the prefix is NOT checked for it.
	sk, mode, reason := resolveKey(eventPayload{HostCredential: "tok_abc.DEF-123_xyz", HostMode: "live"}, " sk_live_setting ")
	if reason != "" || sk != "tok_abc.DEF-123_xyz" || mode != "live" {
		t.Errorf("%q %q %q", sk, mode, reason)
	}
	// No host credential: the setting, no mode.
	sk, mode, reason = resolveKey(eventPayload{}, " sk_live_setting ")
	if reason != "" || sk != "sk_live_setting" || mode != "" {
		t.Errorf("%q %q %q", sk, mode, reason)
	}
}

func TestResolveKeyRejectsBadHostInput(t *testing.T) {
	for name, p := range map[string]eventPayload{
		"no mode":      {HostCredential: "tok123"},
		"bad mode":     {HostCredential: "tok123", HostMode: "prod"},
		"space":        {HostCredential: "tok 123", HostMode: "test"},
		"newline":      {HostCredential: "tok\r\nX-Evil: 1", HostMode: "test"},
		"too long":     {HostCredential: strings.Repeat("a", 513), HostMode: "test"},
		"mode no cred": {HostMode: "test"},
	} {
		sk, _, reason := resolveKey(p, "sk_test_setting")
		if name == "mode no cred" {
			if reason != "" || sk != "sk_test_setting" {
				t.Errorf("%s: mode alone falls back to the setting, got %q %q", name, sk, reason)
			}
			continue
		}
		if reason != "invalid_host_credential" || sk != "" {
			t.Errorf("%s: %q %q", name, sk, reason)
		}
	}
}

// process_payment_intent path: the same host credential and mode guard.
func TestProcessRefusesReaderModeMismatchWithoutPaymentCall(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	f := newFakeStripe(clk)
	f.readerLivemode = "true"
	c := newCharger(f, memKV{}, "evt1")
	c.hostMode = "test"
	out := c.run()
	if out.approved || out.reason != "reader_mode_mismatch" {
		t.Fatalf("%+v", out)
	}
	if f.paymentCalls != 0 {
		t.Errorf("a payment call was made on mismatch: %d", f.paymentCalls)
	}
}

func TestProcessProceedsWhenReaderModeMatches(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	f := newFakeStripe(clk)
	f.readerLivemode = "false"
	f.tapAt = 3 * time.Second
	c := newCharger(f, memKV{}, "evt2")
	c.hostMode = "test"
	out := run(t, c, clk)
	if !out.approved {
		t.Fatalf("%+v", out)
	}
}

func TestHostCredentialNeverEchoedOrLogged(t *testing.T) {
	const tok = "SECRETtoken123"
	var logs []string
	logHook = func(m string) { logs = append(logs, m) }
	defer func() { logHook = nil }()
	api := &listStripe{status: 401, body: invalidKeyBody}
	mk := func(sk string) stripeAPI { return api }
	for _, p := range []eventPayload{
		{Op: "list", HostCredential: tok, HostMode: "test"},
		{Op: "state", Readers: []string{"tmr_a1"}, HostCredential: tok, HostMode: "test"},
		{Op: "list", HostCredential: tok + " bad", HostMode: "test"},
		{Op: "list", HostCredential: tok}, // no mode
	} {
		out := string(readersAnswerFor(p, "", mk))
		if strings.Contains(out, tok) {
			t.Errorf("echoed: %s", out)
		}
	}
	if strings.Contains(strings.Join(logs, "\n"), tok) {
		t.Errorf("logged: %v", logs)
	}
}

// Review 2026-12-14 P1: an app shop whose token was not delivered must never
// fall back to the stored pasted key; an own-key shop keeps today's behaviour.
func TestResolveKeyRefusesStoredKeyWhenHostCredentialRequired(t *testing.T) {
	sk, _, reason := resolveKey(eventPayload{HostCredentialRequired: true}, "sk_live_old_pasted")
	if reason != "invalid_host_credential" || sk != "" {
		t.Fatalf("app shop without a token must not use the stored key: %q %q", sk, reason)
	}
	sk, _, reason = resolveKey(eventPayload{}, "sk_live_old_pasted")
	if reason != "" || sk != "sk_live_old_pasted" {
		t.Errorf("own-key shop keeps the setting: %q %q", sk, reason)
	}
	sk, mode, reason := resolveKey(eventPayload{HostCredentialRequired: true, HostCredential: "tok123", HostMode: "test"}, "sk_live_old_pasted")
	if reason != "" || sk != "tok123" || mode != "test" {
		t.Errorf("token present: %q %q %q", sk, mode, reason)
	}
}

func TestReadersAnswerRequiredWithoutTokenIgnoresStoredKey(t *testing.T) {
	called := false
	mk := func(sk string) stripeAPI { called = true; return &listStripe{status: 200, body: testModeReaders} }
	out := string(readersAnswerFor(eventPayload{Op: "list", HostCredentialRequired: true}, "sk_test_old", mk))
	if called || !strings.Contains(out, `"error":"invalid_host_credential"`) {
		t.Errorf("called=%v %s", called, out)
	}
}

// Review 2026-12-14 P2/T4: Stripe's 401 for a host token is reported as
// invalid_host_credential so the till drops the dead token; own key unchanged.
func TestHostKeyReasonMapsOnlyForHostCredential(t *testing.T) {
	if got := hostKeyReason(declineInvalidKey, "test"); got != declineInvalidHostCredential {
		t.Errorf("host 401 -> %q", got)
	}
	if got := hostKeyReason(declineInvalidKey, ""); got != declineInvalidKey {
		t.Errorf("own key 401 -> %q", got)
	}
	if got := hostKeyReason("network_error", "live"); got != "network_error" {
		t.Errorf("other reasons untouched: %q", got)
	}
}

func TestListAnd401WithHostCredentialAnswersInvalidHostCredential(t *testing.T) {
	mk := func(sk string) stripeAPI { return &listStripe{status: 401, body: invalidKeyBody} }
	out := string(readersAnswerFor(eventPayload{Op: "list", HostCredential: "tok123", HostMode: "test"}, "", mk))
	if !strings.Contains(out, `"error":"invalid_host_credential"`) {
		t.Errorf("list: %s", out)
	}
	out = string(readersAnswerFor(eventPayload{Op: "list"}, "sk_test_own", mk))
	if !strings.Contains(out, `"error":"invalid_secret_key"`) {
		t.Errorf("own key list: %s", out)
	}
	rd := &readerFake{reply: map[string]struct {
		status int
		body   string
		ok     bool
	}{"tmr_a": rep(401, invalidKeyBody)}}
	out = string(readersAnswerFor(eventPayload{Op: "state", Readers: []string{"tmr_a"}, HostCredential: "tok123", HostMode: "test"}, "", func(string) stripeAPI { return rd }))
	if !strings.Contains(out, `"reason":"invalid_host_credential"`) {
		t.Errorf("state: %s", out)
	}
}

func TestTerminal401WithHostCredentialIsInvalidHostCredential(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	f := newFakeStripe(clk)
	f.badKey = true
	c := newCharger(f, memKV{}, "evt1")
	c.hostMode = "test"
	if out := c.run(); out.approved || out.reason != "invalid_host_credential" {
		t.Fatalf("%+v", out)
	}
	f2 := newFakeStripe(clk)
	f2.badKey = true
	if out := newCharger(f2, memKV{}, "evt2").run(); out.reason != "invalid_secret_key" {
		t.Fatalf("own key: %+v", out)
	}
}
