# Review record: Stripe features of epic #8546 (v1.14.0, dark)

Cards: ut-docs#8550, #8562, #8563, #8564, #8565, #8566, #8234, #8235. Decisions: ADR-0198, ADR-0223, ADR-0260.
**Independent review: approved, may be released with the preview off, after the fixes below.** Tested only against a fake written from Stripe's public documentation.

## What changed

- Runs with the preview off:
  - The reader-less test card follows `host_mode`, not the token's prefix, and carries an idempotency key (#8234). A lost
    answer, a 5xx, a 409, a 429 or `processing` on that path is `outcome_unknown`.
  - Handing a payment to the reader carries the key `ut-proc-<PaymentIntent>`. After a Stripe 5xx the prompt is cancelled too.
  - `paid()` in `terminal.go` captures a payment that reads `requires_capture` before it reports it as paid.
  - A reversal releases a payment that is only held (`refund.go`); an ordinary refund does not.
  - A `hold` request is refused before any Stripe call. A reader showing a basket reads `ready`.
  - `validate.sh` checks the type of every setting default (#8235).
- Dark (`stripe_capabilities_preview`): everything else, listed in `docs/stripe-capabilities.md`.

## Risks for the reviewer

1. **Money held but reported as paid, or the reverse.** `terminal.go` `paid()`, `holds.go` `heldOutcome`.
   Tests: `TestHold*`, `TestARetryNeverReportsAnUncapturedPaymentAsPaid`.
2. **Capture twice or too much.** Read first, explicit amount, never above the hold, key with the event id, verdict from a read back.
   Tests: `TestCapture*`, `TestAConflictIsNotADefinitiveRefusal`.
3. **A stored 5xx.** Stripe replays a stored 500 for the same key for at least 24 hours. A capture that got one stays
   `outcome_unknown` under the same event id, until the hold ends or a manager looks. Safe, but it can block a hold:
   `.status` is a condition for switching holds on (see the matrix).
4. **Reversal of a hold.** `refund.go` releases a held payment on a reversal only, never on an ordinary refund.
5. **`ut-proc-<PaymentIntent>` is on the live path.** Each PaymentIntent is handed to a reader once in the code; check that this holds.
6. **Keyless cancels.** Cancelling cannot move money twice, and a replayed refusal would hide the real state, so the
   settle loop sends no key.
7. **Tips belong to the Stripe location.** `apply` changes every reader there.
8. **Race.** `.display clear` and `.inputs cancel` send `cancel_action` only when a basket or our question is showing. A
   payment that starts between that read and the call could still be cancelled; the authorize call then reads the real result. Core should not call them during a payment.
9. **Personal data.** An email address typed on the reader is returned to core once, never logged or stored here.
10. **The contract is a proposal.** The names of `.capture`, `.release`, `expires_at`, `tip_eligible_amount` and `.tipping` follow the
    ut-docs text of 2026-12-24, which is not merged. Compare again before merging.

## Red, then green

| Test | Red message |
|---|---|
| `TestTestCardFollowsHostModeNotTheKeyPrefix` | `host live, token that looks like a test key: charged=true ... want false` |
| `TestApprovalCarriesTheCardLinesForThePrintedReceipt` | `approved=true slip ""` |
| `TestAConflictIsNotADefinitiveRefusal` | `capture 409: map[error:still_held ...]` |
| `TestReversalOfAHoldWithoutAnAnswerIsUnknown` | `reason "payment_intent_unexpected_state"` |
| `TestApplyKeepsOtherCurrenciesAndRefusesAClash` | the euro tips were missing from the update |
| `TestReaderHooksRefuseAReaderInTheOtherMode` | `display: map[ok:true]` |
| `TestReaderShowingACartIsReady` | `State:busy` |
| `TestCustomerCancelButtonDeclinesCancelled` | `reason:customer_canceled` |

The hold, capture, release, increment and input tests were first run against empty stubs.

## Review findings and fixes

| Finding | Fix | Test, red message |
|---|---|---|
| No test for the reader key and the single hand-over | test only | `TestEachPaymentIsHandedToTheReaderOnceUnderItsOwnKey`; without the key: `handed over: ["pi_1 " "pi_2 "]` |
| `clear` sent `cancel_action` with no basket showing | sent only when one is | `TestDisplayClearOnlyWhenABasketIsShowing`: `nothing: map[ok:true], 1 calls sent` |
| Stripe's two expiry codes gave `still_held` | `hold_gone` | `TestCaptureOfAnExpiredHoldIsNeverStillHeld`: `map[error:still_held ...]` |
| A stored 500 blocks a capture's request id | condition in the matrix, with `.status` | - |
| One failed capture in the same step led to a cancel | repeated inside the time budget, new key after a 5xx | `TestManualCaptureTriesAgainInsideTheBudget`: `[409]: ... reason:capture_failed` |
| `isLast4` length not tested | test only | `TestLast4IsExactlyFourDigits`; without the check: `isLast4("42424") = true` |
| Older gap: prompt left on the reader after a 5xx with an error body | cancelled as after a lost answer | `TestReaderPromptIsStoppedAfterAStripe5xx`: `cancel_action 0` |

`manifest.json`, alone and with `connect-manifest.json` merged in, passes the cloud's upload checks (`ValidateForRelease`,
`ValidateUploader`, `ValidateReportManifest` in `pkg/manifest`, ut-cloud main 52ccfc3ef): 0 issues. The plugin has no top-level
`connect` block. The one in `connect-manifest.json` sits in the payment entry's config, which the till reads and the cloud does not check.

## Not checked

- Real Stripe answers.
- A physical reader.
- The plugin inside a till.
- Tills older than v0.45.0.
- Whether a shop already has the preview on.
- Whether the marketplace accepts the release.

## Release

Merging to `main` tags v1.14.0 and publishes it to the marketplace by itself (`auto-tag-release.yml`).
