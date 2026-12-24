# Plan: one run in Stripe's test mode (ut-docs#8546)

What must be seen at Stripe itself before `stripe_capabilities_preview` goes on for a shop. **Not run yet.** Everything below is
proven only against fakes. Stripe pages read on 2026-12-24; "unverified" = Stripe's pages do not say it, the run answers it.

**Set-up.** A sandbox key `sk_test_...` in the GitHub environment `stripe-test` (owner, see `simulated-reader.md`). No live key, no real card,
no customer data. The run registers a `simulated-s700` reader and deletes it at the end. The simulator taps only when it is told to:
`POST /v1/test_helpers/terminal/readers/{id}/present_payment_method` (terminal/references/testing).

**How.** Part A exists: `go test -tags stripelive -count=1 -v -timeout 10m -run '^TestSimulated' ./src/`. Each row of B to F becomes one subtest
of a new `TestSimulatedPreview` in `src/simreader_live_test.go` (same client, same key guard), written before the run. Amounts are
minor units ending in 00: other endings can trigger test declines. "Drop" = the test client carries the request out and hides the answer.

| # | Do | Expect | Proves |
|---|---|---|---|
| A | The 8 existing subtests | as listed in `simulated-reader.md` | sale, decline, timeout, refunds as live today |
| B1 | Sale 1000, then `.status` | `approved`, 1000, the same `pi_` | the look-up by attempt record |
| B2 | B1 with empty storage, at once and after 90 s | at once `approved` or `not_found`; later `approved` | search by `ut_request_id`; the delay (Stripe: normally under a minute) |
| B3 | `.status` while the reader waits, then no tap | `pending`, then `reader_timeout`, then `cancelled` | a waiting payment is never called over |
| B4 | `.status` for an id never used | `not_found` | an empty search |
| B5 | Drop `process_payment_intent`, tap, Pay again with the same id | `approved`, the same `pi_`; the search shows one payment | no second charge; same key, same PaymentIntent |
| B6 | Sale 1000; refund 500, drop the answer; refund 500 under a new id | `outcome_unknown`, then the first `re_`; `amount_refunded` 500 | a lost refund is not paid twice |
| C1 | Hold 5000, then `.status` | `approved`, `held: true`, `expires_at`; status `requires_capture` | a hold takes no money; whether `capture_before` comes (else the end is estimated) |
| C2 | Capture 6000, then 4200, then 4200 again | `still_held`; `captured_amount` 4200; the same again; `amount_received` 4200 | never more than held, taken once, the rest is freed |
| C3 | `.status` of the capture | `approved`, 4200 | contract A, `kind: capture` |
| C4 | New hold, `.release`, `.status` of the release, `.capture` | ok; `approved`; `hold_gone`; status `canceled` | the hold is given back |
| C5 | New hold; drop the capture's answer; `.status` | ok or `outcome_unknown`; `approved` | the case that holds need `.status` for |
| C6 | New hold, `.increment` to 6000, capture 6000 | `held_amount` 6000, or `increment_not_supported` | raising a hold; whether the simulator offers it (unverified) |
| C7 | A hold left alone; look after `expires_at` (two days) | `canceled`; `.capture` answers `hold_gone` | how an expired hold looks; Stripe names no way to speed this up |
| C8 | Setting `stripe_capture_method` = manual, sale 1000 | `approved`, no `held`, status `succeeded` | capture in the same step |
| D1 | `.tipping` `status`, `apply` 10/15/20, `status`; put the old values back | the percentages come back; other currencies unchanged | merge or replace (unverified) |
| D2 | Sale 1000, present with `amount_tip=200`, then `.status` | `tip_amount` 200, PaymentIntent 1200, status the same | the tip is read back and matched |
| D3 | `stripe_tip_mode` = off; then `tip_eligible_amount` 800 | both approved, no 400 from Stripe | the two parameters are accepted |
| E1 | Receipt lines of B1; `.receipt` `read` | card, `AID:` line, both the same | the EMV block is there in time |
| E2 | Sale with `email` buyer@example.com | `receipt_email` on the PaymentIntent | the field only; sending is not tested |
| F1 | `.display` `show`, `clear` | ok, or an error code | whether the simulator has a display (unverified) |
| F2 | `.inputs` `start`, then `succeed_input_collection`; again with `timeout_input_collection` | `done` with values; `ended` | asking for an email address or a signature |
| F3 | A plain test payment with `pm_card_createDispute`, then `.disputes` | one dispute with `due_by` | reading disputes |
| F4 | Sale with `stripe_customer_cancel` on | approved, no 400 | the parameter only: the simulator has no cancel button |

**Stop** and keep everything off when: a payment or refund exists twice; an `approved` without the money at Stripe; a definite refusal for a
payment that Stripe shows as paid. Any other difference: write down Stripe's status, `code` and `type` (never the message, it repeats the key).

**What this run cannot prove.** A real reader (screen, PIN, cancel button, network loss); the till's 30 s limit and the WASM host; the Stripe
App's token and its permissions (needs an installed app in the sandbox); Tap to Pay (cloud broker); live mode.

**Then switch on**, each in its own reviewed release: card lines on the receipt (E1). Holds, when B and C are green, the till has contracts A and C, and
one real reader has done C1 to C4. Tips, when D is green and the plugin has a longer wait with `.cancel`: 18 s is too short for a tip screen.
The others wait for a seam in the till (`stripe-capabilities.md`).
