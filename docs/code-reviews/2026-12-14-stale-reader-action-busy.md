# Stale reader action showed "busy" forever (1.11.2)

Root cause: `oneReaderState` (src/readers.go) treated ANY non-null `action` on the Stripe reader as busy. Stripe keeps the last action (status succeeded / failed) on the reader object after it finishes, so every reader read "busy" after its first payment. Till 0.42.0 started asking this hook for the picker state (ut-docs#6566/#8204), exposing it.

Fix: busy only when `action.status` is `in_progress` (or unreadable: fail safe). New hook op `clear` cancels the reader action (valid ids only) and answers the fresh state; the till calls it from "Reader busy - Clear".
Tests: TestReaderStatesMapping (succeeded/failed action = ready), TestReadersClearCancelsActionOnValidRefsOnly.
