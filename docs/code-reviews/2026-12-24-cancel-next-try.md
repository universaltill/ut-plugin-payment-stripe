# Review record: a cancel during Pay again stops the new try (v1.16.6)

**Independent review: pending.**

Release note: "Cancel now also stops the payment when it is pressed right after Pay again. Before,
the card could still be charged."

## The fault

The cashier taps Pay again after a payment without a clear answer. The plugin first ends the old
payment, then starts a new one. A Cancel pressed in those first seconds was written down for the
old try only, so the new payment went to the reader and the card was charged. v1.16.1 to v1.16.5
do this.

## What changed

The cancel mark carries its time (`At`, Unix ns). A running try also obeys a mark of the try just
before it (Seq-1) when the mark is newer than its own `start` (`cancelForRun` in `src/cancel.go`,
used at both places in `src/terminal.go` that look for a cancel).

Why a time and not a "next try" flag: the till itself sends `.cancel` on Pay again, before the new
payment call, when the cashier had already cancelled the old one (contract section A, case 3). The
request id is the same, so a plain flag would stop every such Pay again. That cancel is older than
the new call and is not obeyed (`TestACancelSentBeforePayAgainLeavesTheNewTryAlone`).

## Look at

1. The comparison uses the till's clock: `time.Now()` in the cancel call against the start of the
   payment call. If the clock jumps back between them, the cancel can be missed. If it jumps
   forward, the till's own cancel can stop the new try: it ends `cancelled`, nothing is charged.
2. `start` is when the plugin's code begins, not when the till sent the call. A cancel handled
   before that counts as older and does not stop the new try. The two calls start the same way, so
   this needs a payment call that starts slower than a cancel sent after it. Pressing Cancel again
   works.
3. Only the newest mark per request id is kept.
4. Unchanged from v1.16.1: the till keeps the request id after `cancelled`, so a cancel that
   arrives after its try has ended stops one later Pay of the same sale. Nothing is charged.
5. A payment that went through is still reported as paid, also after a cancel.

## Tests

Red on v1.16.5 (64d03ea): `TestACancelWhileTheEarlierPaymentIsSettledStopsTheNextTry` gives
`reader_timeout` and `sent to the reader`. `TestACancelDuringALaterTryStopsIt` covers a mutant
that survived in v1.16.1.

Mutations, recorded at d6b5458 and not run again after the merge, each failed a test: no time check, no Seq-1 rule, `>=` instead of `>`,
"always try 0", `rec.Seq-1`, no time stamp. `e.Seq < seq` instead of `e.Seq == seq-1` survives and
cannot be reached. The merge with main did not change this code.

### Stripe test mode, 2026-12-26, simulated S700

`TestSimulatedCancelDuringPayAgain` (`src/simreader_cancel_live_test.go`), 13.00 each, a card
presented as soon as a payment reaches the reader:

| Case | v1.16.5 | v1.16.6 |
|---|---|---|
| Cancel after the old payment was read | **13.00 taken** | nothing taken, both payments `canceled` |
| Cancel after the reader was stopped | **13.00 taken** | nothing taken, both `canceled` |
| Cancel after the old payment was cancelled | **13.00 taken** | nothing taken, both `canceled` |
| The till's own cancel before Pay again | new payment paid once | the same |
| No cancel | new payment paid once | the same |
| The old card was already taken, then Cancel | old payment reported as paid, no new one | the same |

The older `TestSimulatedS700` (sale, refunds, decline, no tap) passes with this version.

The built module in the plugin runtime of till v0.46.2, same sandbox. The line drops while the first
payment waits on the reader (`outcome_unknown`), comes back, then Pay again; the cancel is a second
call while the payment call runs:

| Cancel | published v1.16.5 | v1.16.6 |
|---|---|---|
| during Pay again | approved, **13.00 taken** | `cancelled`, `not_charged`, 0 taken, reader idle |
| before Pay again | approved, 13.00 once | the same |
| none | approved, 13.00 once | the same |

That test was a one-off and is not in the repo. Not run: a real reader, and the buttons on the
till's screen.

Merging to `main` tags v1.16.6 and publishes it by itself.
