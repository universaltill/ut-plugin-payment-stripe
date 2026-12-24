# Review record: `.status`, and no payment without a record (v1.15.0)

**Independent review: Fable at b4c45f2, may be released after M1; M1, M2, M3 (README), L1, L2, L3 fixed since and need a look at the difference.** Tested only against fakes of Stripe's documentation, of the till's host functions and of the cloud's broker.

## What changed

| Point | Before (v1.14.2) | Now |
|---|---|---|
| A payment's reference cannot be stored | sent to the reader anyway; the next try could free a paid sale | cancelled before a reader sees it, `start_failed` |
| Tap to Pay: refunded total not readable at the first refund | sent; if its answer was lost, a new id paid again (1000 for 500) | `refund_not_sent`, nothing sent |
| Tap to Pay: a decline whose end cannot be stored | right, but no test held it | tested on the built module |
| `payment.stripe.status` (ut-docs PR 8775, section A) | not declared | answers `authorize`, `capture`, `release`; reads only |
| A hold at Stripe | not marked | `metadata[ut_hold]=1` (holds are dark) |

`docs/test-mode-run.md` is the plan for the run at Stripe that comes before the preview goes on.

**`refunded_minor` in the cloud's history.** The first commit of the broker (ut-cloud `8796b8d85`) already reads the PaymentIntent with
`latest_charge` expanded in `session_status` and answers `refunded_minor`, without `omitempty`; so does today's `main`. The till's filter passes it
in v0.36.3 (the plugin's minimum) and v0.45.0, and both bind a refund's `session_status` to its PaymentIntent. An additional till sees only its own
payments there, but the cloud refuses its refunds anyway (`device_role_forbidden`). Checked in git, not on the running service.

## Review findings at b4c45f2, fixed since

| Finding | Now |
|---|---|
| M1: storage neither reads nor writes on a retry; the same key returns the first try's payment, paid on the reader; answered `start_failed` | the payment is settled first: paid is approved, cancelled is `start_failed`, else `outcome_unknown` |
| M2: what the shop sees when storage refuses writes | README section; the log names the missing permission (`storage`, `blob:own`) |
| M3: Pay again on a till with contract A and no `.cancel` | release condition in the README (risk 1 below) |
| L1: an unreadable or damaged record counted as no record (`not_found`) | `pending`, `record_unreadable` |
| L2: no `authorize_request_id` skipped the request check | `pending` |
| L3: two paid payments under one request id reported as one approval | `pending`, `paid_twice` |

Red, before the fixes: `paid: reason:start_failed`, `not known: reason:start_failed`; `storage error: map[outcome:not_found]`, `damaged: map[outcome:not_found]`;
`map[... outcome:approved ...]` without a request id and for two payments; on the built module `storage_get -2: "pending" "network_error"`.

## Risks for the reviewer

1. **Pay again on a till with contract A.** Such a till asks `.status` first and, on `pending`, does not send `.authorize`. A payment that is still
   open at Stripe (the cancel failed for the whole 24 s, or the call was killed) then stays `pending`: the sale is locked until New sale, and nothing
   cancels the payment. Today `.authorize` settles it by itself. `.status` may not cancel. It needs either `.cancel` here and a till that
   sends it on Pay again, or a till that sends `.authorize` with the same id after `pending`. No released till asks `.status` yet.
2. **`not_found` rests on Stripe's search**, which is normally less than a minute behind, and is used only when neither the record nor the till has the reference.
   The till may then send the same request again. The same Idempotency-Key returns the same PaymentIntent for at least 24 hours, so that is no second charge.
3. "The hold still stands" is said after two reads, 3 s apart. A capture that Stripe carries out later than that would be called `declined`. The 3 s are ours.
4. A capture on a hold that has ended is `pending`: the contract has no word for it. The same capture sent again answers `hold_gone`.
5. `.status` reports a reader tip also with the preview off, where `.authorize` does not. The amount taken would not match otherwise.
6. A till that cannot store anything takes no reader payment any more. A payment the same key returns is settled first (M1); one still open at
   the end of the 24 s is `outcome_unknown`, also when no reader ever showed it. The first Pay after storage works again can fail once, because the
   same key returns the cancelled payment; the one after that starts a new payment.
7. A Tap to Pay refund now needs the cloud to answer twice. While it cannot give the total, no refund goes out by this way.
8. An open payment is still remembered among the last 8 only. `.status` finds an older one by search; `.authorize` does not search.
9. The till polls `.status` every 3 s while the customer pays: one more GET each time. No `progress` word is sent.

## Tests

Red, before the fix: `cancel lost: approved:true ... calls ... /process_payment_intent`; `kills true, seed 176: freed with "network_error", payments
map[pi_1:succeeded]`; `total not readable: "outcome_unknown", paid 500`, `readable, answer lost: "", paid 1000`; every case of `src/status_test.go` that expects more
than `pending`.

`TestNoSimulatedSaleIsFreedAlthoughPaid`: 40,000 sales of up to six tries, 30 % of writes fail, answers are lost, in half of them calls are killed. None is freed although paid.

Mutations: 29. Seven survived the first run: four now have a test that fails on them, two were lines without effect and are removed, and one is
held by the built-module test, which that run skipped. One did not compile; its rule has its own red test.

Not checked: real Stripe, the real broker, the plugin inside a running till, two till processes.

Merging to `main` tags v1.15.0 and publishes it by itself.
