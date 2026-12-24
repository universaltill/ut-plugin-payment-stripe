# Review record: open refunds, one record each (v1.14.2)

**Independent review: pending.** Tested only against fakes of Stripe's documentation, of the till's host functions and of the
cloud's refund code.

## What changed

| Point | Before (v1.14.1) | Now |
|---|---|---|
| Refund id cannot be stored | sent anyway | first try: `refund_not_sent`, nothing sent; retry: `outcome_unknown` |
| Record cannot be read | looked like "no record" | `outcome_unknown`, nothing sent |
| More than 64 open, or two at once | oldest dropped, or one overwrote the other | one blob for each refund, no limit, none dropped |
| Left unknown by v1.14.0 | paid again once Stripe forgot the key | Stripe's list is read first |
| Unmarked refund of the same amount | locked the sale for good | counts only if made before the update (24 h clock slack) and less than 30 days before the first try |
| New id while an older refund is open | paid 1000 for 500 | the older one is settled first; if it was made with this amount it is this refund, once |
| Storage refuses a write, fallback blob used | the older value in storage was read | the newer one is read |
| Half-done split refund, retry with an impossible plan | unlocked | `outcome_unknown` (a missing or refused key was already safe) |
| Codes sent to the till | Stripe's own codes, `refund_failed` | only codes on the till's list (ut-docs PR 8775) |

Till v0.45.0 (`refundDeclineKey`, `refund_page.go`) unlocks on `refund_denied` and `refund_not_sent` and keeps the refund open on
`outcome_unknown`, which is right for all three. `invalid_host_credential` is still sent: it makes the till fetch a new token.

## Risks for the reviewer

1. **A new refund can be answered with an older one.** Same payment, same amount, older one open and made. If the shop meant a second,
   equal refund and had settled the first by hand, the customer gets one payment and the till shows one refund. The other choice pays twice.
2. For about a month after the update every refund makes one more request (Stripe's list), and an unmarked refund of the same amount
   blocks that amount on that payment. The README says so.
3. A key that may write refunds but not read them: Stripe documents that write includes read.
4. Broker path: each first try asks `session_status` once for the refunded total. If it cannot be read the refund is still sent, and an
   older open one then cannot be settled: the shop could pay twice, at most up to the payment. A Dashboard refund made in between counts as the open one.
5. A record whose refund never settles stays (about 200 bytes) and costs one request for each later refund of that payment.
6. `wazero` is a new dependency for tests only. It is not in the shipped module.

## Tests

`src/refund_unknown_test.go`, `src/holds_test.go`, `src/wasm_refund_test.go` (builds the module and runs it on a fake host).
Red, before the fix: `quota: "", 1 requests`; `evt-0 is gone`; `partial: "", 1 requests`; `it was made: that is this refund: paid 1000, want 500`;
`storage refuses: <nil>, read "1", want "2"`; `a plan that does not add up: "invalid_refund_amount"`.

Mutations: 38, covering the survivors named in the v1.14.1 review and the new rules. Six survived a first run; each now has a test that fails on it.

Not checked: real Stripe, the real broker, the plugin inside a running till, two till processes, tills older than v0.45.0.

Merging to `main` tags v1.14.2 and publishes it by itself.
