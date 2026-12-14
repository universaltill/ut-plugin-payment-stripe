package main

// Host-supplied credential (ADR-0260 s4-s5, ut-docs#8203). The till's broker
// may hand a short-lived OAuth access token (Stripe App install) with ONE call
// as `host_credential`, plus the mode it was issued for as `host_mode`
// ("test" | "live"). The plugin:
//   - uses it for that call only: never stored, never logged, never echoed in
//     any answer (answers are built from fields, not from the payload);
//   - does NOT apply any sk_/rk_ prefix check to it (a token has none); a
//     setting key keeps its old behaviour (the test card still needs sk_test_/
//     rk_test_, see noreader.go);
//   - refuses a reader whose livemode differs from host_mode
//     (reader_mode_mismatch), before any payment call.
// Untagged so `go test` covers it.

import "strings"

const (
	declineInvalidHostCredential = "invalid_host_credential"
	declineReaderModeMismatch    = "reader_mode_mismatch"
	maxHostCredentialLen         = 512
)

// validHostCredential: printable ASCII without spaces or control characters
// (the value goes into an Authorization header), bounded.
func validHostCredential(s string) bool {
	if s == "" || len(s) > maxHostCredentialLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] >= 0x7f {
			return false
		}
	}
	return true
}

// resolveKey picks the credential for one call. A host credential wins and
// needs a valid host_mode; without one the stripe_secret_key setting is used
// (mode "" = no mode guard, as before). reason is invalid_host_credential
// when a host credential is present but unusable: never a silent fallback to
// the setting key, which could be for another mode.
func resolveKey(p eventPayload, settingKey string) (sk, mode, reason string) {
	if p.HostCredential == "" {
		if p.HostCredentialRequired {
			return "", "", declineInvalidHostCredential
		}
		return strings.TrimSpace(settingKey), "", ""
	}
	if !validHostCredential(p.HostCredential) || (p.HostMode != "test" && p.HostMode != "live") {
		return "", "", declineInvalidHostCredential
	}
	return p.HostCredential, p.HostMode, ""
}

// modeMatches: a reader's livemode must equal the host mode. Mode "" = no
// host mode, nothing to compare.
func modeMatches(mode string, livemode bool) bool {
	return mode == "" || (mode == "live") == livemode
}

// hostKeyReason words Stripe's 401 for the credential that was used: a host
// token Stripe refused is invalid_host_credential, so the till drops the dead
// token and pulls a new one; a setting key keeps invalid_secret_key. Other
// reasons pass through. hostMode != "" means the call used a host credential.
func hostKeyReason(reason, hostMode string) string {
	if reason == declineInvalidKey && hostMode != "" {
		return declineInvalidHostCredential
	}
	return reason
}
