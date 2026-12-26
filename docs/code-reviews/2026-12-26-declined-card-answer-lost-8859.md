# Review record: a declined card whose answer was lost frees the sale (v1.16.5, ut-docs#8859)

**Independent review: pending.**

## Why

In the Stripe test mode (2026-12-26, v1.16.4, till universal-till#3136 at 009e17ae7) a card was declined and the till missed the answer. Pay again said "may have been charged" until New sale. Stripe leaves such a payment in `requires_payment_method`, and the status hook answered `pending` for that.

## What changed

`payment.stripe.status` answers `declined` for a payment on record when all of this is true:

1. Stripe shows `requires_payment_method` with a `last_payment_error`.
2. The reader on record no longer collects it: its last action is this payment and `failed`, or it has another payment, or its action is null.
3. Stripe, asked once more, still shows the same.

It still only reads. A payment found by search or by the till's reference has no reader on record and stays `pending`.

## Look at

1. The till frees the sale on `declined`, and the next Pay is a new payment. Can the old one still be paid? Only a reader that still shows it could do that. The payment call puts it on a reader once, and the till does not send that request again after `declined`.
2. The declined payment is not cancelled, because status only reads. It stays at Stripe as incomplete.
3. `action: null` counts as given up. Stripe sets it when an action was cancelled. A missing `action`, another reader's id, another type of action or an unknown status do not count.
4. Two more GETs, only for a declined card.

## v0.46.0

By reading, not run: it has no status question. Pay again calls the plugin again with the same request, and `settleEarlier` cancels the declined payment itself. So the lock is new with universal-till#3136.

## Tests

`src/status_declined_test.go`, red first. Not run yet: the Stripe test mode. Merging to `main` tags v1.16.5 and publishes it by itself.
