# Stripe capability matrix (ut-docs#8550, epic #8546)

What Stripe offers for in-person payments, and what this plugin does with it (v1.15.0). Stripe pages read on
2026-12-24.

- **Everything marked "dark" is off** until the hidden setting `stripe_capabilities_preview` is on. Off = the
  v1.12.0 behaviour, no extra Stripe call.
- **Tested only against a fake** (`src/capfake_test.go`, written from the pages below), unless the row says
  otherwise. No row was tested with a real reader or a Stripe test account.
- "Core" = does the till call it: *yes*, *contract* (shape proposed in ut-docs
  `reference/payment-provider-contract.md`, "Core seams of 2026-12-24", not yet in a till), or *no seam*.

## Built

| Capability | Plugin | State | Core | Stripe page |
|---|---|---|---|---|
| Card payment on a smart reader (server-driven) | `.authorize` | live | yes | terminal/payments/collect-card-payment |
| Late tap, lost answer | cancel, then read the payment; `outcome_unknown` | live | yes | same |
| Refund, full, part, per leg | `.refund` | live | yes | terminal/features/refunds |
| Readers: list and state | `.readers` | live | yes | api/terminal/readers |
| What happened to a payment, capture or release | `.status` | live, also with the preview off | contract A | search, api/payment_intents/object |
| Tap to Pay on iPhone | `stripe_tap` through the till's broker | live | yes | (broker, not this plugin) |
| Card lines on the printed receipt | `receipt_text` on the approve answer; `.receipt` `read` for a reprint | dark | yes, core prints `receipt_text` | terminal/features/receipts, api/charges/object |
| Stripe's own email receipt | payload `email`, `.receipt` `send` | dark | no seam: core sends no customer address to a plugin | terminal/features/receipts |
| Hold, capture full or part, release | `hold: true`, `.capture`, `.release` | dark | contract C | terminal/payments/collect-card-payment, api/payment_intents/capture, api/payment_intents/cancel |
| Hold end warning | `expires_at` on the hold; `.capture` op `status`: `seconds_left`, `expires_soon` (12 h) | dark | `expires_at`: contract C; `status`: no seam | api/charges/object (`capture_before`) |
| Raise a hold | `.increment` | dark | no seam | terminal/features/incremental-authorizations |
| Capture in the same step | setting `stripe_capture_method` | dark | not needed | terminal/payments/collect-card-payment |
| Tip screen on the reader, tip read back | `tip_amount` on the approve answer | dark | yes | terminal/features/collecting-tips/on-reader |
| Tip choices: percentages | `.tipping` `status` / `apply` | dark | contract F | same, terminal/fleet/configurations-overview |
| Tip choices: fixed amounts, smart threshold | `.tipping` with `tip_amounts`, `tip_threshold` | dark | no seam (F has percentages only) | same |
| Tip on part of the amount | `tip_eligible_amount` | dark | contract D | same (`amount_eligible`) |
| No tip screen | setting `stripe_tip_mode`; also when the till took a tip, and on a hold | dark | not needed | same (`skip_tipping`) |
| Basket on the reader | `.display` `show` / `clear` | dark | no seam | terminal/features/display |
| Cancel button on the reader | setting `stripe_customer_cancel`, declines `cancelled` | dark | yes | terminal/payments/collect-card-payment |
| Ask for an email address or a signature | `.inputs` `start` / `result` / `cancel` | dark | no seam | terminal/features/collect-inputs |
| Disputes of a payment | `.disputes` (read only) | dark | no seam | api/disputes |

## Not built, and why

| Capability | Why |
|---|---|
| Longer wait (`authorize_wait_seconds`) and `.cancel` | Changes the live payment (18 s to tap today). On a till with contract A, Pay again only asks `.status`: a payment that is still open at Stripe then keeps the sale locked, and New sale leaves that payment open. A tip screen needs it: **do this before tips go live.** |
| Extended holds | Limited to some merchant categories (terminal/features/extended-authorizations). |
| Tips written on the paper receipt (overcapture) | United States only, some categories (terminal/features/collecting-tips/on-receipt). |
| Offline card payments | Not possible with server-driven readers (terminal/payments/collect-card-payment). |
| Signature image | Only "signed: yes/no" is returned. The image stays at Stripe (7 days) and would need the permission `net:files.stripe.com`. |
| Other questions (phone, number, text, choice) | Stripe forbids card and health data there; a free field invites it. |
| Payouts in the day close | ut-docs#6578. The parsers are in `src/reconcile.go`. |

## Hooks that need a seam in core

All answer one JSON object, exit 0: `{"ok":true,...}` or `{"ok":false,"error":"<code>"}`. While the preview is
off: `not_enabled`, with no Stripe call. Amounts are integer minor units.

```json
// payment.stripe.increment: amount is the new TOTAL; the event id is the idempotency key
{"transaction_ref":"pi_...","amount":6000,"currency":"GBP"}
  -> {"ok":true,"held_amount":6000}
  -> error: card_declined (the old hold stands, held_amount says how much), increment_not_supported, not_held, outcome_unknown

// payment.stripe.capture, op status (read only)
{"op":"status","transaction_ref":"pi_..."}
  -> {"ok":true,"held":true,"held_amount":5000,"captured_amount":0,"currency":"gbp","expires_at":"...","expires_at_estimated":false,
      "seconds_left":90000,"expires_soon":false,"can_increment":true}

// payment.stripe.display: "amount" is the LINE total; total must equal the lines plus tax
{"op":"show","reader_id":"tmr_...","cart":{"currency":"GBP","lines":[{"description":"...","quantity":2,"amount":500}],"tax":0,"total":500}}
{"op":"clear","reader_id":"tmr_..."}
  -> {"ok":true} or error reader_busy (a payment or question is on the screen), invalid_cart

// payment.stripe.inputs: texts come from core in the customer's language; request_id ties the answer to the sale
{"op":"start","reader_id":"tmr_...","request_id":"...","inputs":[{"type":"email","title":"...","description":"...","submit":"...","skip":"...","required":false}]}
{"op":"result","reader_id":"tmr_...","request_id":"..."}
  -> {"ok":true,"state":"waiting"} | {"ok":true,"state":"ended"} | {"ok":true,"state":"done","values":[{"type":"email","value":"..."},{"type":"signature","signed":true}]}
{"op":"cancel","reader_id":"tmr_...","request_id":"..."}

// payment.stripe.tipping, op apply: percentages, amounts, or both with a threshold
{"op":"apply","reader_id":"tmr_...","currency":"GBP","tip_percents":[10,15,20],"tip_amounts":[100,200,300],"tip_threshold":1000}
```

## Going live

1. The run in `docs/test-mode-run.md` (Stripe test account, simulated reader, ut-docs#7081).
2. In `manifest.json`, the card entry's `config`: `"hold": true` and `"tip_eligible_amount": true`. They are left
   out now on purpose: a till that knows them would offer holds that this plugin still refuses.
3. A till with contract A before the preview is switched on for holds. Stripe stores a 500 for the same idempotency key for
   at least 24 hours; a `.capture` that met one stays `outcome_unknown` that long, and only `.status` (built, v1.15.0) or a manager
   settles it sooner.
4. The preview setting on, per shop or by default, in a reviewed release.

## Not verified

- Any real Stripe answer to the dark rows.
- Whether a basket line's `amount` is the unit or the line price. The quantity is written into the text instead.
- Whether updating a tip configuration merges or replaces other currencies. The plugin sends them all and checks the answer.
- Whether the Stripe App's permissions (ADR-0260) allow Terminal configurations, reader display and collect inputs.
- Limits on basket lines (50) and text (60 characters) are ours.
- When a hold ends without `capture_before`: two days after the charge, marked `expires_at_estimated`.
