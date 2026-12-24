package main

import "testing"

func TestOnlineDecision(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		ok     bool
		id     string
		reason string
	}{
		{"wrong key", 401, invalidKeyBody, true, "", "invalid_secret_key"},
		{"card error", 402, `{"error":{"code":"card_declined","decline_code":"insufficient_funds"}}`, true, "", "insufficient_funds"},
		{"succeeded", 200, `{"id":"pi_1","status":"succeeded"}`, true, "pi_1", ""},
		{"no code", 400, `{"error":{"type":"invalid_request_error"}}`, true, "", "declined"},
		// A confirmed charge whose answer was lost, or a Stripe 5xx, may have
		// gone through: unknown, never a decline.
		{"transport", 0, ``, false, "", "outcome_unknown"},
		{"stripe error", 500, `{"error":{"type":"api_error"}}`, true, "", "outcome_unknown"},
		{"same key still running", 409, `{"error":{"code":"idempotency_key_in_use"}}`, true, "", "outcome_unknown"},
		{"processing", 200, `{"id":"pi_1","status":"processing"}`, true, "", "outcome_unknown"},
	}
	for _, c := range cases {
		id, reason := onlineDecision(c.status, c.ok, []byte(c.body))
		if id != c.id || reason != c.reason {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", c.name, id, reason, c.id, c.reason)
		}
	}
}
