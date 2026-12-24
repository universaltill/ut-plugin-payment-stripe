# Review record: open refunds, one record each (v1.14.2)

**Independent review: held at e3ade87 (2026-12-24) for three fixes, listed below and made since. The fixes themselves still need a look.** Tested only against fakes of Stripe's documentation, of the till's host functions and of the
cloud's refund code.

## Review findings, fixed after e3ade87

| Finding | Now |
|---|---|
| Record not deletable after a success: a second, meant refund was answered with the first (500 paid, not 1000) | the record is marked as settled before it is deleted |
| An old unmarked refund held up a first try for up to 30 days | 3 days |
| Broker: an older refund open, total not readable: sent anyway | `refund_not_sent`, also when the first try was killed before it was sent; without a starting total it is still sent |
| Low: one damaged record stopped every refund of the shop | it counts as open on an unknown payment; its refund is still recognised by the mark |
| Low: clock far ahead at the first refund kept the days after the update open | the date is corrected once the clock is right |
| Low: CI could take the `main.go` test from the cache | `-count=1` |
| Low: nothing tested that broker and direct records are kept apart | tested |

## Pay again after an unknown payment (found in the till review)

On a retry the plugin checked the reader (app-connected shops), the key, the currency and the reader id before it looked up the earlier
payment. One Stripe 5xx there was `reader_error`, till v0.45.0 freed the sale, and cash could be taken for a sale the card had paid. Now:

- The earlier payment is looked up first, in `main.go` too. Until it is settled, every refusal is `outcome_unknown`.
- A payment that ended for certain closes its record, so a later refusal can free the sale.
- The retry stops the prompt on the reader of the first try, not on a reader chosen since.
- Tap to Pay already looked up first; now tested, and a hold refusal there is covered too.

## What changed

| Point | Before (v1.14.1) | Now |
|---|---|---|
| Refund id cannot be stored | sent anyway | first try: `refund_not_sent`, nothing sent; retry: `outcome_unknown` |
| Storage does not answer | looked like "no record" | `outcome_unknown`, nothing sent |
| Record is damaged | looked like "no record" | counts as open: looked up first |
| More than 64 open, or two at once | oldest dropped, or one overwrote the other | one blob for each refund, no limit, none dropped |
| Left unknown by v1.14.0 | paid again once Stripe forgot the key | Stripe's list is read first |
| Unmarked refund of the same amount | locked the sale for good | counts only if made before the update (24 h clock slack) and less than 3 days before the first try |
| New id while an older refund is open | paid 1000 for 500 | the older one is settled first; if it was made with this amount it is this refund, once |
| Storage refuses a write, fallback blob used | the older value in storage was read | the newer one is read |
| Half-done split refund, retry with an impossible plan | unlocked | `outcome_unknown` (a missing or refused key was already safe) |
| Codes sent to the till | Stripe's own codes, `refund_failed` | only codes on the till's list (ut-docs PR 8775) |

Till v0.45.0 (`refundDeclineKey`, `refund_page.go`) unlocks on `refund_denied` and `refund_not_sent` and keeps the refund open on
`outcome_unknown`, which is right for all three. `invalid_host_credential` is still sent: it makes the till fetch a new token.

## Risks for the reviewer

1. **A new refund can be answered with an older one.** Same payment, same amount, older one open and made. If the shop meant a second,
   equal refund and had settled the first by hand, the customer gets one payment and the till shows one refund. The other choice pays twice.
2. For four days after the update every refund makes one more request (Stripe's list), and an unmarked refund of the same amount can hold
   up that amount on that payment for 3 days. A refund v1.14.0 left unknown more than 3 days ago is not recognised and could be paid again.
   The same holds while the till's clock is days ahead. The README names the first two.
3. A key that may write refunds but not read them: Stripe documents that write includes read.
4. Broker path: each first try asks `session_status` once for the refunded total. An older open one without a
   starting total, or with a damaged record, cannot be settled and the new one is sent: the shop could pay twice, at most up to the payment. A Dashboard refund made in between counts as the open one.
5. A record whose refund never settles stays (about 200 bytes) and costs one request for each later refund of that payment.
6. Pay again: with a dead app token the retry says `outcome_unknown`, not `invalid_host_credential`, so till v0.45.0 does not fetch a new
   token on that answer. The sale stays locked until the token is replaced by another way (expiry) or a manager settles it.
7. An open payment is remembered among the last 8, and not at all if both storage and its fallback refuse the write. Unchanged.
8. The test card without a reader is not covered: test mode only, no real money.
9. `wazero` is a new dependency for tests only. It is not in the shipped module.

## Tests

`src/refund_unknown_test.go`, `src/holds_test.go`, `src/wasm_refund_test.go` (builds the module and runs it on a fake host).
Red, before the fix: `quota: "", 1 requests`; `evt-0 is gone`; `partial: "", 1 requests`; `it was made: that is this refund: paid 1000, want 500`;
`storage refuses: <nil>, read "1", want "2"`; `a plan that does not add up: "invalid_refund_amount"`.
Red, before the review fixes: `paid 500 and 500 of 1000`; `more than 3 days before: "outcome_unknown"`; `first try: "", paid 1000`;
`another payment: "refund_not_sent", paid 0`; `held up by a Dashboard refund: "outcome_unknown"`.
Red, pay again (`src/charge_retry_test.go`): `reader 5xx, PaymentIntent succeeded: reason:reader_error`; `first call GET /v1/terminal/readers/tmr_1`.

Mutations: 69, covering the survivors named in the v1.14.1 review and the new rules. Ten survived a first run; each now has a test that fails on it.

Not checked: real Stripe, the real broker, the plugin inside a running till, two till processes, tills older than v0.45.0.

Merging to `main` tags v1.14.2 and publishes it by itself.
