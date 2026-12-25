# Review record: a new refund after a closed one (v1.16.2)

**Independent review: approved at `85b6dba` with four follow-ups (below), all closed in this PR; the follow-ups themselves are not reviewed yet.** Finding H1 and M1 of the review of ut-docs PR 8818. Contract: ut-docs `reference/payment-provider-contract.md` at `39506191c` (`closed_refunds`, `refunded_amount`). Tested only against fakes; no Stripe account was used.

## The fault, and whether it happens today

Reproduced with the code of the released till v0.45.1 (its refund handler, journal, boot check, "Mark as handled" and WASM runtime) and the published module of v1.16.1, against a fake Stripe in the till's HTTP client:

1. A refund of 1.20 is made by Stripe, its answer is lost. The till says "did not confirm".
2. The till restarts; the refund is listed under Payments needing attention.
3. A manager presses **Mark as handled**.
4. A new refund of the sale:

| New refund | v1.16.1 | v1.16.2 |
|---|---|---|
| the same amount | approved, nothing sent; the till records a return as paid | `refund_not_sent`, nothing recorded |
| another amount (2.40) | sent: 3.60 paid, 2.40 booked | `refund_not_sent` |
| the first was never made | sent | not sent within 10 minutes of the first, then sent |

The probe is not in the till repository; the same cases are in `src/refund_closed_test.go`, on both paths (Stripe and the cloud broker).

## What changed

- `src/refundsettle.go` (new): settles older refunds before a new one. `refunded` closes the record. `not_refunded` and no decision ask Stripe, also about a record on another payment of the sale and about an id without a record. Money that is neither booked nor ours counts as made after `not_refunded`.
- The record notes the last try, not only the first (`last`).
- A new refund is not answered from an older one any more (`Taken` is only read, for records of v1.14.2 to v1.16.1).
- A manager's Retry of a reversal (`reversal:<id>:<n>`) is still the same refund.

## Risks for the reviewer

1. **More refusals on till v0.45.1.** After "Mark as handled" of a refund that was made, that payment cannot be refunded on the till again (README: what unblocks it). Before, another amount went through, which was right when it was meant as a second refund. The event does not tell the two apart.
2. **v0.45.1 words `refund_not_sent` as "declined ... choose another method"**, which can lead to cash on top. The plugin cannot change that text. Till PR 3173 has the right one (`refund.error.declined_earlier_unconfirmed`).
3. "Not made" is Stripe's list plus ten minutes since the last try. If a request could reach Stripe later than that, it would be a second payment.
4. Direct path without `refunded_amount`: a refund made in the Dashboard counts as unexplained only after `not_refunded`; without a decision it does not block.
5. Broker path: the total is all there is. A repeat of an id that was approved but never heard by the till, together with a `not_refunded` about another id and unbooked money, is told `refund_not_sent` although it was made. No second payment follows.
6. Nothing changes on a `partial` refund's own repeat.

## Tests

Red before the change (extract):

```
made, handled, same amount, direct: told "" with 500 paid, want "refund_not_sent" with 500
made, not refunded, larger, direct: told "" with 1200 paid, want "refund_not_sent" with 500
made, refunded, same amount, direct: told "" with 500 paid, want "" with 1000
direct [], 5 minutes later: told "", paid 300
a split refund: told "", paid map[pi_A:900 pi_B:600]
```

Older tests that pinned the old rule were changed or removed: "first settles the open one" (direct, broker), "only taken for the same one", and the last steps of six others. The built module is covered by `src/wasm_refund_test.go`.

Mutations: 33 of the new lines. One survives and is equivalent (closing a record that does not exist).

## Follow-ups of the review

| | Before | Now |
|---|---|---|
| S1: 5.00 made on card A, answer lost, "Mark as handled", then 5.00 to card B | sent, 10.00 paid | `refund_not_sent`; sent after 10 minutes when Stripe shows that the first was not made |
| S2: a sale whose event names no payment, while any other sale has an open refund | refused | sent; the payment comes from the sale's link before the record is written |
| S3: a list row that is null, or has no id or amount | counted as 0, sent | the list is not readable: `refund_not_sent`, a repeat stays unknown |
| S4: split tap refund with a damaged record anywhere, or an older split that was never made | refused without end | the damaged record is skipped; each payment's total is asked by name, and a refund that was not made is cleared |

S5 asked for tests of three conditions that were right. Each fails when its condition is removed: a split tap refund beside an older open one with no decision (now settled per payment in `tapSettleOlder`), a 200 answer without a list (`{}`, `"data": null`), and an older tap refund shown as not made before, when Stripe now shows money the till has not booked.

- **Records of v1.16.1 have no sale.** On another payment such a record is taken for one of another sale, so that refund is sent, as before; on its own payment it blocks. Blocking on all of them would stop every sale of the shop. Its own repeat writes the sale down.
- **Tap to Pay, till v0.45.1:** the till binds a refund to one payment and refuses the calls of a refund of several, so there a split tap refund is never sent at all. The total of another card is refused too: such an older refund is cleared by one refund to each card.
- **Not covered:** an open refund on the reader and a new one through Tap to Pay (or the other way round) in one sale. They are two methods with separate records, like card and cash. Closed in v1.16.3: `2026-12-25-reader-and-tap-refunds.md`.
- Provider calls of a refund with nothing older open are unchanged (tests count the lists read and the status calls).

Red before the change:

```
made true: told "", paid map[pi_A:500 pi_B:500 pi_C:100], want "refund_not_sent"          (S1)
told "refund_not_sent", paid map[pi_A:500], 4 lists read                                  (S2)
null []: told ""    {"id":"re_1","amount":null,"status":"succeeded"} []: told ""           (S3)
a damaged record somewhere: "refund_not_sent"    []: never made: "refund_not_sent"         (S4)
another card of the sale: "", paid map[pi_A:500 pi_B:500]                                  (S1, tap)
```

Mutations of these lines: 35; two survive and change nothing that is sent.

Not run: real Stripe, a till with `closed_refunds`.

Merging to `main` tags v1.16.2 and publishes it by itself.
