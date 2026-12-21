# Review record: capabilities + Connect Stripe, shipped dark (v1.13.0)

Cards: ut-docs#8550 (capabilities, epic #8546), ADR-0260 / epic ut-docs#8198 (Connect Stripe).
Reviewer: independent subagent (Fable), read-only, over `git diff origin/main...HEAD`.

## Findings and fixes

| # | Severity | Finding | Fix | Test (red -> green) |
|---|----------|---------|-----|---------------------|
| 1 | BLOCKING | The `setup` page entry gives every manager a /menu tile even while dark (core draws a tile for every page entry; the empty document hides only the Card readers card). | The whole Connect Stripe manifest surface moved to `connect-manifest.json`; only `scripts/dev-bundle.sh` merges it. | `TestReleaseManifestCarriesNoConnectSurfaceWhileDark` |
| 2 | SHOULD-FIX | Tills below 0.43.0 reject a `payments.providers` slot, so v1.13.0 would fail to install there. | Same as 1; `min_pos_version` stays 0.36.3. | same |
| 3 | SHOULD-FIX | Hidden flags keyed on the `currency` choice could show on a till whose stored currency is outside the options. | Flags are keyed on the bool `stripe_test_card_without_reader`. | `TestManifestDeclaresBothDarkFlagsOffAndHidden`, `TestDarkFlagControllerIsABool` |
| 4 | SHOULD-FIX | Gate wiring sat in wasip1-only `main.go`, untested. | Untagged `applyCaps`, `reportedTip`, `capHookAnswer`; `main.go` only calls them. | `TestChargerOptionsWiring` (dark create/process bodies equal legacy, no tip), `TestCapHookAnswerDarkMakesNoCall` (0 Stripe calls) |
| 5 | SHOULD-FIX | `scripts/package.sh` packaged whatever `bin/` held (could be a devinstall build). | `package.sh` rebuilds with `env -u UT_DEV_INSTALL scripts/build.sh` first. | gate: release tarball manifest/entries checked |
| 6 | SHOULD-FIX | Manual capture could start calls past `hardDeadline`. | `captureHeld` checks `inBudget()` before every call; spent = `outcome_unknown`. | `TestManualCaptureRespectsTheCallBudget`, `TestManualCaptureReleaseRespectsTheCallBudget` |
| 7-9 | NIT | Dead `io` import, key resolved before the flag check, `_ = a`. | Fixed. | - |

Red: with ungated stubs for `applyCaps`/`reportedTip`/`capHookAnswer` and the old manifest, 6 tests failed
(the five above plus `TestManifestDeclaresBothDarkFlagsOffAndHidden`). Green: `go test ./...` 240 passed, 0 failed.
First gate commit: 4 tests red against an ungated stub, then green (see its commit message).

Not changed here: `stripe_reader_id` (main) uses the same `currency in ["never"]` pattern as finding 3; follow-up for #8253.
