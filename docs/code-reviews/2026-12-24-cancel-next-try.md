# Review record: a cancel during Pay again's settle stops the new try (v1.16.2)

**Independent review: pending.** Follow-up of the review of PR 33 at 9f87c89. Tested only against fakes.

## Finding from the review of PR 33

The till keeps the request id after `cancelled`. The reviewer cites universal-till
internal/pages/pos_api.go:685, :1186, :1195 and internal/pos/service.go:2266. I read
`TenderAttemptID()` (service.go:1975-1990): the same basket gets the same id back on every
retried tender, and only a reset or `RotateTenderAttemptIDIf` clears it. So risk 1 of v1.16.1
can happen: a cancel resent after its try ended stops one later Pay of the same id. It is
safe: the try ends `cancelled` and nothing is charged.

Note: ut-docs PR 8775 (payment-provider-contract.md, section A) still says "the next Pay is a
new try with a new `authorize_request_id`". The till does not do that yet.

## What changed

| Item | Before (v1.16.1) | Now |
|---|---|---|
| Mutant "always try 0" at src/cancel.go:86 survived | no test sent a cancel through the hook during a later try | `TestACancelDuringALaterTryStopsIt`: two tries end with `reader_timeout` (Seq 2), and the hook cancels the third try while it polls |
| Cancel in the first seconds of Pay again | `settleEarlier` moves Seq on, so the mark (old Seq) was lost and the new try went to the reader | the mark carries its time (`At`, Unix ns). The running try also obeys a mark of Seq-1 that is newer than its own `start` (`cancelForRun`) |

Why a time and not just a "next try" flag: the contract (section A, case 3) has core send
`.cancel` on Pay again *before* the new authorize, when the cashier had already cancelled and
`.status` still says `pending`. With the same request id, a plain flag would stop that Pay again
at once. That cancel is older than the new authorize's start, so the new try does not obey it
(`TestACancelSentBeforePayAgainLeavesTheNewTryAlone`).

## Risks for the reviewer

1. The comparison uses the till's clock: the hook's `time.Now()` against the authorize's
   `start`. Both run in the same till process. If the clock jumps back between them, a cancel
   made during the settle can be missed: the cashier presses Cancel again, and the mark then
   carries the new Seq. If the clock jumps forward, core's case-3 cancel can stop the new try:
   it ends `cancelled` and nothing is charged. A mark stamped at exactly `start` counts as older.
2. Only the newest mark per request id is kept. A later cancel replaces an earlier one.
3. Unchanged: risk 1 of v1.16.1 (above), a record that cannot be read, app-connected shops
   get no token with `.cancel`.

## Tests

Red before the change: `TestACancelWhileTheEarlierPaymentIsSettledStopsTheNextTry`:
`{... reason:reader_timeout ...} (calls [GET /v1/payment_intents/pi_1 POST /v1/payment_intents
POST /v1/terminal/readers/tmr_1/process_payment_intent ...])` and `sent to the reader`.
`TestACancelDuringALaterTryStopsIt` passes on v1.16.1 code and fails on the mutant.

Mutations (each fails a test): no time check (2 tests), no Seq-1 rule, `>=` instead of `>`,
"always try 0", `rec.Seq-1`, no time stamp. One mutant cannot be reached and survives:
`e.Seq < seq` instead of `e.Seq == seq-1`. Only the newest mark per id is kept, and during a run
the record holds the running Seq or the one before it.

Not checked: real Stripe, a running till.

Merging to `main` tags v1.16.2 and publishes it by itself.
