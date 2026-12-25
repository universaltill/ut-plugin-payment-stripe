# Review record: reader and Tap to Pay refunds of one sale (v1.16.3)

**Independent review: approved at `a506d73`; after it only text changed.** Follow-up of PR 34 (v1.16.2, approved at `b084160`), on top of its branch. Tested only against fakes; no Stripe account was used.

| | Before (v1.16.2; the first row also v1.16.1) | Now |
|---|---|---|
| 5.00 made by the reader, answer lost, "Mark as handled", then 5.00 by Tap to Pay, or the other way round | sent, 10.00 paid | `refund_not_sent` |
| a tap refund that was made, closed as "not refunded", then a refund on the reader | sent | `refund_not_sent` |
| S6: an older split tap refund that never arrived, and the till has booked exactly Stripe's total | sent at once | waits ten minutes, unless the total shows the older one |
| S7: the plugin stopped after a split tap refund was written down and before the older ones were checked; the same id again | not checked, sent | checked; `Sent` is written before the first call, and only that skips the check |

## How

- The records of both ways are in one place. They meet by the sale's id only; a record without one (v1.16.1) stops no other method.
- `settleTapHere` (reader side): the tap refund carries no mark of ours, so its totals decide (`judge`, shared with the tap side). Stripe is asked with the shop's key. That key may belong to another account than the tap payment, so an empty list counts only when the key can read the payment itself.
- Tap side: a reader record is weighed by the payment's total, asked by name. Till v0.45.1 refuses that, so there it blocks until a refund on the reader settles it.
- A refund with nothing older open in its sale makes the same calls as before (tested: reader 0 reads, tap 1 status call).

## Risks for the reviewer

1. That Stripe answers with an error for a payment of another account is not verified; the code does not rely on it.
2. A tap refund that was made, on an account the shop's key cannot read, blocks the reader side until the till says "refunded" or its total is booked. On v0.45.1 the way out is the Dashboard.
3. A split tap refund that a version before v1.16.3 left open has no `Sent`. Its repeat is checked first. When an older refund blocks it, the answer is `outcome_unknown`, not `refund_not_sent`, because it may have been sent.

## Tests

`src/refund_twoways_test.go`. Red before the change (extract):

```
made: told "", paid 500 on the reader and 500 by tap, want "refund_not_sent", 500 and 0        (reader, then tap)
made, empty: told "", paid 500 on the reader and 500 by tap, want "refund_not_sent", 0 and 500 (tap, then reader)
too early: "", paid map[pi_A:300 pi_B:150]                                                     (S6)
told "", 2 refund calls, paid map[pi_A:900 pi_B:200]                                           (S7)
```

Mutations of the new lines: 28. Three survive and change nothing that is sent.

Not run: real Stripe, a till with `closed_refunds`.

Merging to `main` tags v1.16.3 and publishes it by itself. The base of this PR is `main` and it holds all commits of PR 34, so merging this one alone is enough: v1.16.2 is never tagged or published. Do not merge PR 34 on its own before it.
