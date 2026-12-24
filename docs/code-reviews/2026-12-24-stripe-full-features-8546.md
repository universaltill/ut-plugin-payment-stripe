# Review record: Stripe features of epic #8546 (v1.14.0, dark)

Cards: ut-docs#8550, #8562, #8563, #8564, #8565, #8566, #8234, #8235. Decisions: ADR-0198, ADR-0223, ADR-0260.
**Independent review: pending.** Tested only against a fake written from Stripe's public documentation.

## What changed

- Live now: the reader-less test card follows `host_mode`, not the token's prefix, and carries an idempotency key
  (#8234). A lost answer, a 5xx, a 409 or `processing` on that path is `outcome_unknown`. Handing a payment to the reader
  carries the key `ut-proc-<PaymentIntent>`. `validate.sh` checks the type of every setting default (#8235). A reader
  showing a basket reads `ready`. A `hold` request is refused before any Stripe call while the preview is off.
- Dark (`stripe_capabilities_preview`): everything else, listed in `docs/stripe-capabilities.md`.

## Risks for the reviewer

1. **Money held but reported as paid, or the reverse.** `terminal.go` `paid()`, `holds.go` `heldOutcome`.
   Tests: `TestHold*`, `TestARetryNeverReportsAnUncapturedPaymentAsPaid`.
2. **Capture twice or too much.** Read first, explicit amount, never above the hold, key with the event id, verdict from a read back.
   Tests: `TestCapture*`, `TestAConflictIsNotADefinitiveRefusal`.
3. **A stored 5xx.** Stripe replays a stored 500 for the same key for at least 24 hours. A capture that got one stays
   `outcome_unknown` under the same event id, until the hold ends or a manager looks. Safe, but it can block a hold.
4. **Reversal of a hold.** `refund.go` releases a held payment on a reversal only, never on an ordinary refund.
5. **`ut-proc-<PaymentIntent>` is on the live path.** Each PaymentIntent is handed to a reader once in the code; check that this holds.
6. **Keyless cancels.** Cancelling cannot move money twice, and a replayed refusal would hide the real state, so the
   settle loop sends no key.
7. **Tips belong to the Stripe location.** `apply` changes every reader there.
8. **Race.** `.display clear` and `.inputs cancel` read the reader, then send `cancel_action`. A payment started in
   between could be cancelled; the authorize call then reads the real result. Core should not call them during a payment.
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

## Release

Merging to `main` tags v1.14.0 and publishes it to the marketplace by itself (`auto-tag-release.yml`).
