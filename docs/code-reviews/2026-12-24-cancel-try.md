# Review record: the cancel belongs to one try (v1.16.1)

**Independent review: pending.** Follow-up of the review of PR 32 at 670289e. Tested only against fakes.

## What changed

| Finding | Before (v1.16.0) | Now |
|---|---|---|
| M1: six mutants survived | no test failed on them | a test for each: `stop()` with a paid payment and with an unknown one (at the reader and before it), a cancel for another request id, `not_charged` beside `outcome_unknown`, `not_charged` without a request id, a blob error other than -2 (built module: -3 and -6 are `record_unreadable`, -2 reads storage) |
| L1: late `.cancel` for an approved hold | posted a cancel that Stripe honours on `requires_capture`, releasing the hold | the PaymentIntent is read first; it is cancelled only while it waits for a card (`requires_payment_method`, `requires_confirmation`, `requires_action`); held, paid, processing or unreadable is left alone |
| L2: mark compared in whole seconds on the till's clock | a cancel and a new Pay in the same second: the new Pay was cancelled | the mark names the try (request id and `attemptEntry.Seq`, the counter in the Idempotency-Key); a try that ended for certain moves Seq on |
| L3: no key and the write refused | not said | README: the hook answers `cancel_not_recorded`, the till shows "Cancelling" until the payment call ends by itself (at most about 25 s): a tap is approved, otherwise `reader_timeout`, nothing charged |

Stripe: docs.stripe.com/api/payment_intents/cancel (read 2026-12-24) allows a cancel when the status is `requires_payment_method`, `requires_capture`, `requires_confirmation`, `requires_action` or, in rare cases, `processing`; on `requires_capture` "the remaining `amount_capturable` is automatically refunded".

## Risks for the reviewer

1. A cancel resent for a try that has already ended, followed by a new Pay under the same request id, stops that one new try (`cancelled`, nothing charged). The contract gives the next Pay a new request id after `cancelled`; till v0.45.0 is not checked for this.
2. A cancel whose mark could not be written and whose PaymentIntent cannot be read does nothing at Stripe; the payment call ends by itself.
3. When the record cannot be read, the cancel is not written down (`record_unreadable`): the try it belongs to is not known.
4. Unchanged from v1.16.0: app-connected shops get no token with `.cancel` from the till.

## Tests

Red before the change: `second try: ... reason:cancelled` (L2); `held: calls [... POST /v1/payment_intents/pi_1/cancel]`, the same for `paid` and
`cannot be read` (L1). The M1 tests passed on the code and fail on the mutants (below).

Mutations: 8 (the six survivors of the last review, L1, L2). All fail a test now.

Not checked: real Stripe, a running till.

Merging to `main` tags v1.16.1 and publishes it by itself.
