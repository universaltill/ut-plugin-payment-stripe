# No silent test payment + reader list (plugin 1.11.0)

Dev self-record (Dev agent), written so the pre-commit gate has a record on the branch.
The independent Tester and Reviewer run after this commit (orchestrator); their findings are appended here.

## Change
- No reader id: legacy `stripe` entry declines `no_reader_chosen`, no Stripe request. The test card
  (pm_card_visa / pm_card_chargeDeclined) runs only with setting `stripe_test_card_without_reader` on AND an
  sk_test_/rk_test_ key (src/noreader.go). A reader id always goes to the Terminal flow.
- Hook `payment.stripe.readers` op `list` returns the account's readers (src/readerlist.go); serial/IP dropped,
  malformed ids skipped, 401/403 mapped, Stripe's message never read.

## Tests (written first, seen failing)
src/noreader_test.go, src/readerlist_test.go: fake Stripe records requests; no pm_card_ request without the
setting; live key never; list fields, location filter validation, error mapping.

## Open for Tester/Reviewer
Not run against real Stripe. Till shows a generic decline for `no_reader_chosen` until a till card lands.

## Addendum: host-supplied credential + mode guard (ADR-0260 s4-s5, ut-docs#8203)

Dev self-record; independent Tester/Reviewer still to run.

- `src/hostcred.go`: `resolveKey` (host token wins, needs `host_mode` test|live, charset/length checked,
  no fallback to the setting on a bad token), `modeMatches`. No sk_/rk_ prefix check for the host token.
- `list`: rows carry `livemode`; mismatch or missing livemode -> `reader_mode_mismatch`, empty list; still <=16, serial/IP dropped.
- authorize (`terminalCharger.checkReaderMode`): GET reader first, mismatch -> decline `reader_mode_mismatch`, no POST made (fake counts payment calls = 0).
- Tests first, seen failing (build failure on missing symbols): `TestListWithHostCredential_ReturnsReaders`, `TestListRefusesLivemodeTrueUnderTestMode`, `hostcred_test.go`
  (bad inputs, mismatch with zero payment calls, match proceeds, token never in answers/logs).
- Open: payload field names `host_credential`/`host_mode` are the plugin's choice (ADR-0260 text not available on this machine; the till card must match them).
  Not run against real Stripe; app-token behaviour with Terminal unverified. `state` op does not check mode (read-only). Simulated-card helper still `sk_test_` only.

## Addendum: Reviewer (Fable) and Tester findings, fixed 2026-12-14 (P1, P2)

Sources: `temp/reviewer-stripeapp-2026-12-14.md`, `temp/tester-stripeapp-2026-12-14.md`. Tests written first (build failure, then red).

- **P1 no silent fallback:** new payload field `host_credential_required`. `resolveKey` with the field set and no host credential returns `invalid_host_credential`, never the stored `stripe_secret_key`; the readers hook answers the same with no Stripe call. An own-key shop (field absent) keeps the setting. Tests: `TestResolveKeyRefusesStoredKeyWhenHostCredentialRequired`, `TestReadersAnswerRequiredWithoutTokenIgnoresStoredKey`.
- **P2 401 with a host token:** `hostKeyReason` maps `invalid_secret_key` to `invalid_host_credential` when the call used a host credential (list, state, authorize incl. mode check, refund, no-reader charge); a setting key still answers `invalid_secret_key`. Decline codes are otherwise unchanged. The till drops the dead token on this code. Tests: `TestHostKeyReasonMapsOnlyForHostCredential`, `TestListAnd401WithHostCredentialAnswersInvalidHostCredential`, `TestTerminal401WithHostCredentialIsInvalidHostCredential`.
- Also: `simreader_live_test.go` used an unkeyed `terminalCharger` literal that stopped compiling under `-tags stripelive` after `hostMode` was added; now keyed.
- Not done: P3 (test-card check by `host_mode`), P4 (release hygiene: re-sign at release, release notes name the no-reader change). Version stays 1.11.0 (same unreleased change).
- Not run against real Stripe.

## Addendum: release failure fixed 2026-12-14 (1.11.1)

The marketplace refused 1.11.0 (HTTP 422 manifest_invalid): the `bool` setting `stripe_test_card_without_reader` had the string default "false"; the server validator needs a JSON boolean. Fixed (`default_value: false`), version 1.11.1; v1.11.0 was tagged but never published. Pre-flight: manifest-only change plus the version pin in `TestTapManifest`; `scripts/validate.sh` and `go test` pass.
