# Review — Stripe payout reconcile parsers, unwired (ut-docs#6579)

Date: 2026-12-08 · Lane: `lane:local` (orchestrator, local gate) · Branch: `feat/6579-reconcile-parse` · Version 1.10.2

Pre-flight: gofmt, go vet (host + wasip1), go test, scripts/build.sh, validate.sh, guard-plugin-i18n.sh, package.sh, check-version-bump.sh all pass locally.

## Findings

- Money: amounts parse only as integers in minor units (`minor` rejects decimals and quoted numbers); no float, no rounding. `net == amount - fee` is enforced per line; a mixed-currency payout is never `Balanced`.
- Fail closed: an error body, a non-list, a wrong id prefix or an unknown payout status never reads as "no payouts".
- Errors never echo the body (it can carry the key). No key, no HTTP, no new permission, no network host.
- Unwired: nothing outside `reconcile.go` and its tests references `parsePayouts`, `parseBalanceTxns` or `buildReconcile`; the manifest is unchanged apart from the version bump required by the guard.
- Open: host event route and fetch are #6578; identifier proof against test mode waits for #7081.
