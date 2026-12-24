# Review record: `.cancel`, `not_charged`, shop id (v1.16.0)

**Independent review: pending.** Tested only against fakes of Stripe's documentation and of the till's host functions.

## What changed

| Point | Before (v1.15.0) | Now |
|---|---|---|
| `payment.stripe.cancel` | not declared: the till said the plugin cannot cancel | cancels this request's PaymentIntent, and the reader's prompt only while it shows that PaymentIntent; writes the cancel down first |
| A cancel before the payment is stored | would have been lost | the running authorize does not send the payment to the reader, or stops it at the next poll |
| Code for a payment cancelled during the poll | `canceled` (not on the till's list) | `cancelled` |
| `not_charged` | never | `true` when Stripe confirmed that no try of the request took money; never with `network_error` or `outcome_unknown` |
| Shop id | none | `metadata[ut_store]` from payload `store_id`, when it is a plain id |
| `.status` with blob:own not granted | always `record_unreadable` | reads plugin storage (no fallback blob can exist without the permission) |
| Test gaps from the PR 31 review | `-1` from `storage_get`, a failed read of a fallback blob | tested |

Contract: ut-docs PR 8775 at `94ecccc`, `reference/payment-provider-contract.md`: section A (`.cancel` is ADR-0201's abort; sent again when its
answer was lost; never cancel another payment) and the Refund section (`not_charged`, the Stripe row of its table).

**secret_last4 (ut-docs#7580): left out.** docs.stripe.com/keys (read 2026-12-24) names only the prefixes (`pk_`, `sk_`, `rk_`, with `_test_`/`_live_`)
and says secret keys "must be kept confidential". Stripe documents no length, no alphabet, and no masked form with the last characters; the keys
best-practices page says nothing about showing part of a key. Whether the last four are safe to show is therefore unverified, and the card says to leave
it out when in doubt. It would also need `min_pos_version` 0.39.0.

**Shop id.** No till sends a shop id to a payment plugin today: the authorize payload is `method, amount, reference, currency, plugin_id` plus the
seam fields, and `shop.context.v2` has the shop's name, not its id (universal-till `internal/data/core_views.go`). The plugin reads `store_id` if it comes;
the field name is a proposal and needs a line in the contract and a till change. Stripe: 50 keys, keys up to 40 characters, values up to 500,
metadata not shown to customers unless the integration shows it (docs.stripe.com/metadata, docs.stripe.com/api/metadata).

## Risks for the reviewer

1. **Till v0.45.0 changes with this release:** it sends `.cancel` when the plugin declares it, so the Cancel button now stops the payment. A tap that
   went through first is still approved.
2. **App-connected shops:** the till (branch `feat/6577-payment-status`, `withHostCredential`) sends no token with `.cancel`. The cancel is then only
   written down: it works while the payment call runs, not afterwards (New sale on a locked payment). Needs `"cancel"` in that list in the till.
3. Between reading the reader and `cancel_action` the reader could switch to another payment (milliseconds). Only possible with two tills on one reader.
4. The cancel mark is compared with the payment call's start, both on the till's clock. A clock set back between the two could make a cancel be ignored
   or apply to the next try of the same request id.
5. `not_charged` trusts the record of the last 8 payments. A try of the same request id that has dropped out of it is not seen.
6. `ended()` covers `create_failed` after a Stripe 5xx: a PaymentIntent may then exist, but it never reached a reader, so it cannot have taken money.
7. blob:own taken away after a fallback blob was written: `.status` then reads the older value in storage.
8. `store_id` is inert until a till sends it.

## Tests

Red before the change: the new test files did not compile (`unknown field storeID`, `undefined: cancelAnswer`, `declineAnswer` with three
arguments). Each new rule was then checked by a mutation (below).

Mutations: 21. Four survived the first run and one did not compile; each now has a test that fails on it (an old fallback blob that cannot be read,
`cancelled` for a payment cancelled during the poll, `network_error` from the reader check, a reader that shows another payment, `store_id` on the
built module).

Not checked: real Stripe, a running till, two till processes, the Stripe App.

Merging to `main` tags v1.16.0 and publishes it by itself.
