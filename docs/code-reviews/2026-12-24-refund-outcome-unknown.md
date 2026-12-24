# Review record: a refund without a clear answer could be paid twice (v1.14.1)

**Independent review: approved for release at 12926aa (2026-12-24).** Tested only against fakes of Stripe's documentation and of the cloud's refund code.

Open after the review, planned for v1.14.2:

- `guardRefund` still sends the refund when its id could not be stored. With failing storage, a lost answer followed by a refusal
  and a new id paid 1000 instead of 500. Two refunds at once, more than 64 open refunds, or an upgrade in the middle of an unknown
  refund can leave the id unrecorded in the same way.
- A sale can stay locked: the broker reports most definite Stripe refusals as `provider_unavailable`, and an older unmarked refund
  of the same amount stops the lookup.
- 9 of 22 mutations survived, among them the host denial on a retry, the same-amount check, the limit of 64 and the `main.go` wiring.

Not checked: real Stripe, the real broker, the plugin inside a running till, two till processes, tills older than v0.45.0.

## The fault

The till treats only `refund_outcome_unknown`, `outcome_unknown` and `refund_partial` as "money may have moved"
(`refundDeclineKey`, universal-till `refund_page.go`). The plugin answered `network_error` for a lost answer,
`refund_failed` for a 5xx and `lock_timeout` for a 429. The till recorded a decline, unlocked the sale, and the next try had a new id.

| Refund | Lost answer or 5xx, then a new id |
|---|---|
| Partial, 500 of 1250 | paid 1000 |
| Split, 900 over two payments | paid 1400 |
| Split, older till without an amount per payment | paid 1000 for 500 |
| Full, one payment | paid once: Stripe refuses more than the payment, but the till never recorded the refund |
| Through the cloud broker, partial | paid 1000 for 500 |
| Through the cloud broker, full | paid once, never recorded |

A retry with the same id was safe while Stripe kept the key (24 hours or more). After that it paid again too. A key revoked, or a
till disconnected, between two tries of one id also turned "unknown" into "declined".

## The fix

- Anything that does not prove "nothing was refunded" is `outcome_unknown`, on both paths.
- The refund's id is stored before anything is sent, and removed only when the result is certain.
- A retry of a stored id reads Stripe's refund list first (`metadata[ut_refund_key]`). It sends nothing when the list cannot be read.
- The broker path passes on only listed refusals. It also read a refund with status `failed` as done; it no longer does.

## Risks for the reviewer

1. A 500 that Stripe stored without making the refund keeps the sale's refund open for as long as Stripe keeps the answer.
   That is on purpose: `docs.stripe.com/error-low-level` says not to use a new key before the first outcome is known.
2. The retry needs a key that may read refunds. Without it the refund stays unknown.
3. A refund sent by v1.14.0 and repeated by v1.14.1 under the same id has another body. Stripe answers `idempotency_error`, which is `outcome_unknown`.
4. `tapRefundNotSent` in `tap_flow.go` was copied from ut-cloud and universal-till main on 2026-12-24. A wrong entry there could pay twice; a missing one only locks.
5. The wiring in `main.go` (`refundEventID`) runs only in the WASI build and has no unit test; `refundDecline` itself has one.

## Tests

`src/refund_unknown_test.go`. Red, before the fix:
`partial, lost answer: PAID 1000 for a refund of 500, the till was told ["network_error" ""]`;
`["provider_unavailable, done"]: PAID 1000 for a refund of 500, the till was told ["provider_unavailable" ""]`.

Not checked: real Stripe answers, the plugin inside a till, the real cloud broker.

Merging to `main` tags v1.14.1 and publishes it by itself.
