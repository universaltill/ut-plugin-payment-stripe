# Review record: a declined card whose answer was lost frees the sale (v1.16.5, ut-docs#8859)

**Independent review: the declined card is approved at c24f783. The part "Tills before 0.43.0" was read at 2f22b8b without findings; after it only this record changed.** The first round, at 7001905, found that a reader which failed with `connection_error` counted as given up; fixed below.

## Why

In the Stripe test mode (2026-12-26, v1.16.4, till universal-till#3136 at 009e17ae7) a card was declined and the till missed the answer. Pay again said "may have been charged" until New sale. Stripe leaves such a payment in `requires_payment_method`, and the status hook answered `pending` for that.

## What changed

`payment.stripe.status` answers `declined` for a payment on record when all of this is true:

1. Stripe shows `requires_payment_method` with a `last_payment_error`.
2. The reader on record no longer collects it: its last action is this payment and `failed` with a `failure_code` other than `connection_error`, or it has another payment, or its action is null.
3. Stripe, asked again after 3 seconds, still shows the same.

It still only reads. A payment found by search or by the till's reference has no reader on record and stays `pending`.

## Look at

1. The till frees the sale on `declined`, and the next Pay is a new payment. Can the old one still be paid? A reader that still shows it could, or Stripe itself when the reader lost its connection while the card was authorised. Both answer `pending`, and the wait covers a payment that finishes late.
2. The till may send the same request again after `declined`: with two cards on one sale, when the other one is unknown, it keeps the request id. The record stays open, so `settleEarlier` cancels the old payment before it makes a new one (`TestPayAgainAfterDeclinedCancelsTheOldPaymentFirst`).
3. The declined payment is not cancelled, because status only reads. Stripe says to cancel a failed PaymentIntent before a new one is created. Nothing found in the plugin or the till collects the old one; a later change could let the till send `.cancel` after this `declined`.
4. `action: null` counts as given up. Stripe sets it when an action was cancelled. A missing `action`, another reader's id, another type of action or an unknown status do not count.
5. Two more GETs and the wait, only for a declined card. The till waits 10 seconds for Pay again, but 4 seconds for the progress panel, which may then show nothing new.

## Tills before 0.43.0

A side-by-side run of the published 1.16.4 and this version on released tills found that 1.16.4 does not start on tills 0.36.3 to 0.42.0: every card payment fails with `"payment_connect" is not exported`. The module has imported that function since v1.13.0, for the Connect Stripe panel, which is off and not in the release manifest. Those tills compare `min_pos_version` with a fixed "2.5.0", so they install the plugin anyway, and a higher minimum would not help them.

The release build no longer imports it (`src/connect_noimport.go`); a dev build for a debug till still does. `TestReleaseBuildRunsOnTheOldestTill` reads the imports of the built module, red first.

Run on 2026-12-26 on the real runtime of tills v0.36.3, v0.42.0, v0.43.0, v0.44.0 and v0.46.0, with a fake Stripe over TLS, preview off and on: paid with a refund, declined, Stripe down, unclear then Pay again, and Cancel while the payment runs. On v0.36.3 and v0.42.0 the published build does not start and this one works. On the other three both builds make the same calls and give the same answers.

## v0.46.0

Run once in the test mode with v1.16.4: it does not lock. It has no status question. Pay again calls the plugin again with the same request, and `settleEarlier` cancels the declined payment itself. So the lock is new with universal-till#3136.

## Tests

`src/status_declined_test.go`, red first.

Stripe test mode, 2026-12-26, head 8015884, simulated reader, till at universal-till 009e17ae7:

| Case | Result |
|---|---|
| Declined, answer lost, Pay again, then a good card | freed, then one charge |
| The reader shows the declined payment again | stays locked; paid on the reader, booked once |
| The action was cancelled at Stripe | freed, then one charge |
| Accepted, answer lost, Pay again | booked once, no new payment |
| The declined payment afterwards | `requires_payment_method`, nothing received, not cancelled |

Real values: a declined card gives `failed` with `failure_code: card_declined`; `cancel_action` gives `action: null`. Pay again took about 4 seconds.

Not run: `connection_error` (Stripe describes no way to simulate it, so only the fakes cover it) and a real reader. Merging to `main` tags v1.16.5 and publishes it by itself.
