# No silent test payment + reader list (plugin 1.11.0)

Dev self-record (Dev agent), written so the pre-commit gate has a record on the branch.
The independent Tester and Reviewer run after this commit (orchestrator); their findings are appended here.

## Change
- No reader id: legacy `stripe` entry declines `no_reader_chosen`, no Stripe request. The test card
  (pm_card_visa / pm_card_chargeDeclined) runs only with setting `stripe_test_card_without_reader` on AND an
  sk_test_/rk_test_ key (src/noreader.go). A reader id always goes to the Terminal flow.
- Hook `payment.stripe.readers` op `list` returns the account's readers (src/readerlist.go); serial/IP dropped,
  malformed ids skipped, 401/403 mapped, Stripe's message never read.

## Tests (written first, seen failing)
src/noreader_test.go, src/readerlist_test.go: fake Stripe records requests; no pm_card_ request without the
setting; live key never; list fields, location filter validation, error mapping.

## Open for Tester/Reviewer
Not run against real Stripe. Till shows a generic decline for `no_reader_chosen` until a till card lands.
