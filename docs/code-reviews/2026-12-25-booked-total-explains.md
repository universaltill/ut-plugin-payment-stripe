# Review record: the booked total explains an older refund (v1.16.4)

**Independent review: approved at `424cfd3`; after it one test, one README sentence and this record changed.** On top of PR 35 (v1.16.3). Tested only against fakes; no Stripe account was used.

The till changes its question: a manager types the total that the provider shows as refunded for the whole sale. When it equals what the till has recorded, the till closes the unclear refund as `not_refunded`, also when that refund was made and is already booked under another id. v1.16.3 then refused every later card refund of the sale.

| The older refund was made, closed as `not_refunded` | v1.16.3 | v1.16.4 |
|---|---|---|
| `refunded_amount` is Stripe's total, nothing pending | `refund_not_sent` | sent |
| the same, a refund on that payment is pending or not finished | `refund_not_sent` | `refund_not_sent` |
| Stripe shows more than `refunded_amount` | `refund_not_sent` | `refund_not_sent` |
| the till has booked more than Stripe shows, refund on the reader | `refund_not_sent` | `refund_not_sent` |
| no `refunded_amount` (till v0.45.1) | `refund_not_sent` | `refund_not_sent` |
| made by Tap to Pay and **pending**, total booked, then a refund on the reader | sent | `refund_not_sent` |

The last row is a second, small fault in the same rule: the reader side read the rows of the tap refund but did not look at "pending". It is stricter now.

The change is in `settleOlder` and `judge` (`src/refundsettle.go`). It is decided per payment. No provider call is added.

## Risks for the reviewer

1. The plugin trusts `refunded_amount`. A till that counts a refund there that it did not book would unblock a wrong one.
2. Tap to Pay side: the broker gives only a total, so "pending" cannot be seen there. Unchanged; an equal total was already enough.
3. Without a decision an equal total was enough before, also with a pending refund. Unchanged.
4. The ten minutes after the last try still count, also when Stripe shows the older refund as made and booked.
5. **A sale paid by two cards:** an event for card B only does not carry `refunded_amount` of card A. An older refund made on card A then still blocks card B, until a refund that lists card A goes through. This is the "missing" case and is not weakened here; the till can solve it by saying the booked total of every payment of the sale.

## Tests

`src/refund_booked_test.go`; one row of `TestOddDecisions` pinned the old rule and was turned. Red before the change (extract):

```
direct 500, all booked: told "refund_not_sent", paid 500
direct 300, later, all booked: told "refund_not_sent", paid 500
a split, card A booked: "refund_not_sent"
both booked: "refund_not_sent", map[pi_A:500 pi_B:300]
booked, but pending: told "", paid 100 on the reader and 500 by tap, want "refund_not_sent", 0 and 500
```

The broker path passed before the change. Mutations of the new lines: 11, all fail a test. The review found one more that survived (booked more than Stripe shows); `TestMoreBookedThanStripeShowsBlocks` fails on it now.

Not run: real Stripe, a till that sends `refunded_amount`.

Merging to `main` tags v1.16.4 and publishes it by itself. The base of this PR is `main` and it holds all commits of PR 34 and PR 35, so merging this one alone is enough: v1.16.2 and v1.16.3 are never tagged or published. Do not merge PR 34 or PR 35 on its own before it.
