# Stripe Card Payments — Universal Till plugin

Take card payments through **Stripe**, on the authorize-before-tender seam: the
till asks Stripe to charge the amount **before** completing the sale, and only
finishes if Stripe approves (a decline leaves the basket intact).

## Configure (plugin settings)

- **Secret key** (`stripe_secret_key`) — your Stripe secret key (`sk_test_…` for testing,
  `sk_live_…` in production). One plugin, per-merchant key — nothing hardcoded.
- **Currency** (`currency`) — `auto` (default: the sale's currency, else the shop's) or a pinned code; a mismatch with the sale declines `currency_mismatch`.
- **Card reader ID** (`stripe_reader_id`) — no longer shown (v1.12.0, ut-docs#8253): add your Stripe reader on the till's Card readers page (Settings -> Payments -> Card readers, Universal Till 0.36.3 or later). The setting stays declared but hidden so a till set up earlier keeps its saved id (no Stripe till is affected by the old-till gap: this plugin already needed till 0.36.3 or later). It was the Stripe Terminal reader this till drives (server-driven
  readers: BBPOS WisePOS E, Stripe Reader S700). It was set per till; the reader is now chosen per sale on the till. **Without a reader the payment is declined with
  `no_reader_chosen` and nothing is charged** (v1.11.0): a shop that expects a
  card tap never silently takes a fake payment.
- **Test card without a reader** (`stripe_test_card_without_reader`, global, off by
  default) — testing only. When on AND the key is `sk_test_`/`rk_test_` (or the till connected through the
  Stripe App in test mode), a sale with no reader is charged to Stripe's test card
  (see Test mode). A live key or a live connection never uses it.

Each field shows its name and a help line on the settings page (the setting key
shows on hover). A wrong, revoked or expired secret key declines every payment
with the reason `invalid_secret_key` (HTTP 401 from Stripe); the reason appears in
the till log, not on the cashier's screen. The labels are English only for now
(`locales/en.json`, shipped in the package); other languages come later through
Weblate (ADR-0160 §2).

Grant it `net:api.stripe.com` (declared in the manifest).

## Test mode

Only with `stripe_test_card_without_reader` on and a test key, and no reader chosen.
Deterministic outcomes, like a demo terminal — no real money:
- amount minor units ending in **13** → Stripe's decline test card → **declined**
- anything else → Stripe's approve test card → **approved**

Verified end-to-end against the live Stripe test API (real PaymentIntents:
approve → `succeeded`, decline → `generic_decline`).

## Production / real cards

This reference uses Stripe **test payment methods** (card-not-present) to prove
the integration. A real deployment swaps the test `payment_method` for a live
card source — **Stripe Terminal** (a certified reader) is the POS path. The
authorize/approve/decline logic and settings are unchanged.

### Reader timeout (late taps)

The till waits 30 seconds for a card payment. With a reader
(chosen on the till's Card readers page), the customer has about 18 seconds to tap; then the plugin
cancels the reader prompt and the PaymentIntent. A cancelled PaymentIntent can't
be charged, so a tap after that is refused. If the card was already being read,
the plugin waits for the result and reports a payment that went through as paid.
If Stripe gives no answer in time (a very slow network), the payment is declined
as `outcome_unknown`. Tap **Pay** again on the **same basket** after any card
timeout: the plugin checks the earlier payment first and approves it if it went
through, without charging again. If you change the basket instead, check the
reader or the Stripe dashboard before charging again (ut-docs#6304).

A card the reader declines (v1.5.0, ut-docs#6440) is declined at once with
Stripe's reason (for example `insufficient_funds`) instead of after the 18
seconds as `reader_timeout`.

## Refunds (v1.4.0, ut-docs#6438)

Refunding a Stripe sale on the till refunds the original PaymentIntent. The
plugin finds it in this order: the reference the till itself stored with the
sale (`transaction_ref`, `original_payments`, newer till versions), then the
plugin's own link file, then the per-sale keys written by v1.3.0 and older
(still read, never written again). Until the till stores the reference itself,
the plugin links each sale to its charge in 256 fixed files in its own blob
store (`blob:own`, at most 8 MiB, oldest first out). A sale that could not be
linked safely (for example two card sales of the same amount settling at the
same moment) is **not** linked; refunding it declines with
`unknown_original_payment` and must be done in the Stripe dashboard. The plugin
never guesses a charge. Before v1.4.0 a till stopped linking new sales after
about 1,000 card sales (the host allows a plugin 1,024 storage keys); update the
plugin by hand on each till, plugins do not auto-update.

### Split-tender refunds, one amount per leg (v1.8.0, ut-docs#6603)

When the till names an amount for each original payment (`refund_amount` on
`original_payments`, sent only when a sale has two or more Stripe payments), the
plugin refunds exactly that amount on each PaymentIntent, in order, and never
chooses a payment itself. The total must equal the refund and no leg may exceed
what it took (amount plus tip). Otherwise it declines before calling Stripe:
`invalid_refund_amount`, `unknown_original_payment` (a leg without a
reference) or `too_many_original_payments` (more than 16 legs). If a later leg
fails after an earlier one was refunded, it declines `refund_partial`: tap
Refund again on the same screen to finish, and do not refund the rest another
way. A definite refusal (for example `amount_too_large`) does not go away with a
retry: finish that leg in the Stripe Dashboard. Each leg uses
`Idempotency-Key: ut-refund-<event>-<PaymentIntent>-<amount>`, so a retry replays
the legs already refunded instead of refunding them again. Reversals ignore `refund_amount`. Per-leg
refunds are tested against fakes of Stripe's documented behaviour, not a live
account.

### When Stripe gives no clear answer (v1.14.2, step 3 changed in v1.16.2 to v1.16.4)

A lost answer, a Stripe 5xx, a 409 or a 429 on a refund is declined as
`outcome_unknown`: the money may be on its way back.

What to do (till v0.45.0):

1. Press Refund again for the **same** refund, on the same screen. The plugin
   first looks in Stripe's list of refunds, reports the refund it finds, and sends
   nothing when it cannot read the list.
2. If that keeps failing, restart the till. A manager then checks the payment in the
   Stripe Dashboard and settles it under **Settings > Payments > Payments needing
   attention**.
3. A new refund of the same sale is a separate refund. The plugin never answers it from
   the first one. It asks Stripe about the first one and then:

   | Stripe shows the first refund as | The new refund, whatever its amount |
   |---|---|
   | not made (or failed, canceled), and 10 minutes have passed since it was last tried | is sent, any amount, also without a decision |
   | made or pending | is **not sent** (`refund_not_sent`) |
   | unknown: Stripe cannot be asked, or it was tried less than 10 minutes ago | is **not sent** (`refund_not_sent`): try again later |

   This also holds for a refund to **another card of the same sale**. Only a refund that
   v1.16.1 or older left open does not count there: its record does not name the sale, and
   it must not stop other sales. If one was left unknown before the update, look in the
   Dashboard before you refund to another card.

   Tap to Pay on iPhone: the till lets the plugin read only the card that is refunded. An
   open refund on another card of the sale blocks until the next refund to that other card,
   which asks for its total. An open refund of several cards is cleared the
   same way, card by card, when it was never made.

   **One sale paid by the card reader and by Tap to Pay** (v1.16.3): an open refund of
   one of them also stops a refund of the other (`refund_not_sent`); before, both were
   paid. What clears it:
   - Stripe shows that it was not made, 10 minutes after it was last tried. The reader
     side can see this when the shop's key belongs to the Stripe account that took the
     tap payment. The Tap to Pay side cannot see it on till v0.45.1 and older.
   - Or the next refund on **its own** method: refund the reader's card with the reader's
     method, the tap card with Tap to Pay. When the first refund was never made, that one
     goes through, and then the other method is free too.
   - When it was made, only the table below helps.

   **An older tap refund of several cards that was never made, till v0.45.1:** refund one
   card at a time with Tap to Pay, 10 minutes or more after the **last try** of the older
   one (trying the older one again starts the 10 minutes again). The first try
   is refused (`refund_not_sent`) and clears that card; the refund to the **other** card
   then goes through. With more cards, each one but the last is refused once. After that
   the refused card can be refunded again, and the reader works too. Trying the same card
   twice does not help. If a reader refund of the same sale is also open and was never
   made, more tries are refused: refund the reader's card once, then the tap cards one by
   one, then the reader's card again.

   **Do not pay cash on top.** `refund_not_sent` here means that the customer may already
   have the money of the first refund. Look at the payment in the Stripe Dashboard.

**A payment stays blocked** while the first refund was made and the till has not said that it
counted it. What unblocks it:

| Till | How |
|---|---|
| v0.45.1 and older | Not on the till: it does not tell the plugin what a manager decided or what it has booked. Refund the rest in the Stripe Dashboard. |
| a till that sends `closed_refunds` (universal-till PR 3139 and its follow-up, in no release on 2026-12-25) | The manager chooses **Refunded** for the first one. **Not refunded** is checked with Stripe on every refund. It does not unblock a refund that Stripe shows as made, unless the next row applies. |
| a till that sends `original_payments[].refunded_amount` (same) | Once the till has booked exactly what Stripe shows as refunded on that payment, also without a decision, and from v1.16.4 also after **Not refunded** when nothing is pending there. When Stripe shows more, it stays blocked. Tap to Pay sees only the total, not whether a refund is pending. |

Rules:

- The plugin writes each refund down before it sends it. If it cannot, it sends
  nothing and declines with `refund_not_sent`.
- `refund_denied`: Stripe refused the refund for good. `refund_not_sent`: nothing was
  sent. The till may offer the refund again after either.
- A refund that Stripe answered with a 500 without making it stays unknown for as long
  as Stripe keeps that answer (at least 24 hours).
- Versions before v1.14.1 did not mark their refunds. An unmarked refund of the same amount on the same payment (also one made in
  the Dashboard) may be the one that was asked for, so the plugin answers
  `outcome_unknown` and sends nothing. This applies only to a refund made before the
  update, or up to a day after it, and only for 3 days after that refund was made.
  A refund that is already held must be settled as in step 2; one started after those
  3 days ignores it. If a refund was left unknown before the
  update and is more than 3 days old, check the Dashboard before you repeat it.
- Tap to Pay on iPhone goes through the cloud, which gives a total and no list. If that
  total cannot be read, the plugin sends nothing (`refund_not_sent`): try again later.
  A refund left open without such a total (v1.14.2 or older) blocks a new one while the
  payment shows any refunded money that the till has not booked.

### Pay again after an unknown payment (v1.14.2)

When a card payment ended as `outcome_unknown`, tap **Pay** again on the same basket.
The plugin looks up the first payment before anything else. If it went through, it is
this sale's payment. If it was cancelled, a new one starts. Until that is known, every
other problem on the retry (reader, key, connection, currency, a setting) is also
answered as `outcome_unknown`, so that the till does not free the sale for cash. If it
stays so, check the payment in the Stripe Dashboard first.

Since v1.15.0 a payment goes to the reader only after its reference is stored.

### When the till cannot store anything for the plugin (v1.15.0)

The plugin needs the permissions `storage` and `blob:own`. If the till refuses its
writes (a permission not granted, or the storage is full), the shop sees this:

- **Card payments on a reader** are declined with `start_failed` and nothing reaches the
  reader: take the payment another way. If Stripe returns the payment of an earlier try
  on Pay again, the plugin checks it first: paid is approved, open stays
  `outcome_unknown`.
- **Refunds** are declined with `refund_not_sent`, and nothing is sent.
- The till log says which permission is missing ("permission storage not granted" or
  "permission blob:own not granted"). A manager grants it on the plugin's page.

### What happened to a payment: `payment.stripe.status` (v1.15.0)

A till with the outcome lookup (ut-docs `reference/payment-provider-contract.md`,
section A; not in till v0.45.0) can ask what became of a payment, a capture or a release.
The plugin only reads: its own record, else the till's reference, else Stripe's search by
`metadata[ut_request_id]`. It answers `approved` only for exactly the asked amount (a tip
taken on the reader is in `tip_amount`), `cancelled`, `declined` (capture or release: the
hold still stands), `not_found`, and `pending` for everything else. A payment whose card
was declined is `declined` too (v1.16.5), once the reader no longer collects it (its action
failed, it has another payment, or it was stopped) and Stripe still shows no payment 3
seconds later. While the reader may still ask for a card, cannot be read, or failed with
`connection_error` or without a reason, the answer stays `pending`. Stripe keeps the
declined payment as incomplete; the same request sent again cancels it first. It works with the
preview switch off. Tap to Pay keeps the cloud's own lookup. It answers `pending` when its
record cannot be read, when the till sends no request id, and when two payments went
through for one request (`paid_twice`: check the Dashboard and refund one).

**Release condition (v1.15.0).** No till may ask `.status` before Pay again until
this plugin has a `.cancel` hook, or the till falls back to `.authorize` after `pending`.
Met since v1.16.0 for shops with their own key. For shops connected through the Stripe
App it is still open: the till sends no app token with `.cancel` yet, so a cancel after
the payment call has ended reaches Stripe only through the next `.authorize`.

### Cancel: `payment.stripe.cancel` (v1.16.0)

The cashier's Cancel on the waiting screen, and (on a till with the outcome lookup) New
sale or Pay again for a payment that is still open. The plugin only asks; the answer to
the payment comes from the running payment call or from `.status`.

- It cancels only the payment of that request: the PaymentIntent on record, and the
  reader's prompt only while the reader shows that very payment.
- It writes the cancel down first, for this try of the request. A payment call that is
  still running then never sends its payment to the reader, and stops it at the next look
  (about one second). A tap that already went through stays paid. After a try that ended
  for certain, the next Pay is a new try and is not affected.
- Pay again first settles the payment the earlier try left open. A Cancel pressed in those
  first seconds also stops the new try (v1.16.6). A cancel the till sends before Pay
  again, for a payment it had already cancelled, is older than the new try and leaves it
  alone.
- It cancels the payment at Stripe only while it still waits for a card. An approved
  hold, a payment that went through, or one it cannot read is left alone.
- **When the cancel cannot be written down and there is no usable key** (the till refuses
  the plugin's storage, and the key is missing or the shop is connected through the
  Stripe App), the cancel is lost: the hook answers `cancel_not_recorded`, and the till
  shows that it is cancelling until the payment call ends by itself. That takes at most
  about 25 seconds: the customer's tap is approved, otherwise the payment ends with
  `reader_timeout` and nothing is charged.
- The same cancel may come more than once; that is not an error.
- The payment then declines with `cancelled` (until v1.15.0: `canceled`, which the till
  does not list).
- On till v0.45.0 the Cancel button now does something: it used to say the plugin has
  no cancel.

### `not_charged` on a decline (v1.16.0)

A declined payment carries `"not_charged": true` when Stripe confirmed that no try of
that request took money: every earlier try is cancelled, and this one was cancelled,
refused or never created. It is never sent with `network_error` or `outcome_unknown`,
and not when the record of earlier tries cannot be read.

### Shop id on the payment (v1.16.0)

When the till sends `store_id` with the payment (no till does yet; the name is a
proposal), the PaymentIntent gets `metadata[ut_store]`, so payments of two shops on one
Stripe account can be told apart. Only an id of letters, digits, `-` and `_`, at most 64
characters, is used; anything else is left out. Stripe allows 50 keys and 500 characters
per value, and does not show metadata to customers (docs.stripe.com/metadata).

## Reader per call and reader state (v1.9.0, ut-docs#6566)

A till with a reader registry names the Terminal reader for each card sale
(`reader_id` in the authorize payload). The plugin uses it instead of
the hidden `stripe_reader_id`; with no `reader_id` (an older till, or a single-reader
till) it uses the hidden setting exactly as before, so v1.x stays backward compatible.
The id must look like `tmr_` plus 1 to 64 letters or digits. A payload id that
does not is declined with `invalid_reader` before any Stripe call, and the
setting is **not** used instead (that would charge a different physical
reader). The id goes into a Stripe URL path, which is why it is checked.

The plugin also answers the read-only hook `payment.stripe.readers`
(`{"op":"state","readers":["tmr_..."]}`, at most 16 per call) with
`ready`, `busy` (a reader action is in progress), `offline`, or `unknown`
(any unclear answer, or a rejected key). A reader Stripe does not know is
`offline` with `reader_unreachable`. Nothing is changed on the reader.

### Find readers: op `list` (v1.11.0)

The same hook `payment.stripe.readers` also answers `{"op":"list"}` (optional
`"location_id":"tml_..."`): the account's Terminal readers, at most 16, as
`{"readers":[{reader_id,label,device_type,status,location}]}` (GET
`/v1/terminal/readers`; Stripe's serial number and IP are dropped). A failure
answers `{"readers":[],"error":"<code>"}` with `invalid_secret_key`,
`key_lacks_terminal_read`, `no_secret_key`, `invalid_location`, `network_error`
or `stripe_error`. A restricted key needs **Terminal Readers: read**. Read-only,
no new permission (`net:api.stripe.com` is already declared). The till can use it
to offer or auto-register a reader (a test shop with a test key: its sandbox
reader); the plugin never adds a reader itself.

#### Host-supplied credential and mode (ADR-0260, v1.11.0)

When the shop connected through the Stripe App (OAuth install), the till's
broker passes a short-lived **access token** with one call: payload
`host_credential` plus `host_mode` (`"test"` or `"live"`), on `list`, `state`
and `authorize` (the process-payment-intent path). Rules:

- The token is used for that call only: never stored, never logged, never
  echoed in any answer. It wins over `stripe_secret_key` and needs a valid
  `host_mode`; an unusable one (spaces or control characters, over 512 chars,
  no mode) answers `invalid_host_credential`, with **no** fallback to the
  setting key (that could be for another mode).
- The `sk_`/`rk_` prefix is not required for it (a token has none). For
  the test-card setting `host_mode` `test` decides, never the token's look.
- `list` rows carry `livemode`. A reader whose `livemode` differs from
  `host_mode` (or has none) refuses the whole answer with
  `{"readers":[],"error":"reader_mode_mismatch"}`.
- Authorize first reads the reader (GET, no payment) and declines
  `reader_mode_mismatch` before creating any PaymentIntent.
- The list stays bounded (at most 16 rows; serial number and IP dropped).

Not verified against real Stripe: the token format, Terminal server-driven
calls with an app token, and sandbox install (ADR-0260 open items).

Refunds still go by the original charge (`transaction_ref`). A `reader_id` on
`original_payments[]` is accepted and ignored: a removed or offline reader
never blocks a refund. Amounts stay integer minor units; reader ids are logged
masked (last 4) at most.

## More Stripe features (v1.14.0, not switched on)

Holds with a later capture, card lines on the receipt, tip choices, the basket on
the reader, a cancel button and questions on the reader are built but **off**
(`stripe_capabilities_preview`, hidden). They were tested only against a fake made
from Stripe's public documentation. What exists, what is missing and what the till
must do: `docs/stripe-capabilities.md`.

## Testing against a simulated reader (v1.10.1, ut-docs#7081)

An opt-in test (`go test -tags stripelive`) registers Stripe's simulated S700 reader in test mode and runs the plugin's real sale, decline, timeout, refund and reader-state code against it. It needs a Stripe TEST secret key (`sk_test_...`) in `STRIPE_TEST_TERMINAL_KEY` and skips without it; it never runs in normal CI or for merchants. See `docs/simulated-reader.md`.

## Build

```sh
bash scripts/build.sh   # -> bin/plugin.wasm (GOOS=wasip1 GOARCH=wasm)
```

## Tap to Pay on iPhone (stripe_tap, v1.10.0)

A second payment entry, "Tap to Pay on iPhone", for a till whose phone is the card reader. It needs the permissions `device:tap_to_pay` and `net:payment_broker`, which a manager grants (they are not granted automatically). It holds no Stripe key and never calls Stripe itself: it asks the till's payment broker, which confirms every payment before a sale completes. The `net:api.stripe.com` permission stays for the original "Card (Stripe)" entry only. Needs till 0.36.3 or newer.
