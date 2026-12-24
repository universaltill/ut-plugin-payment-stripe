package main

// Attempt records for retry settlement (ut-docs#6304). They live in ONE
// bounded storage key: the host caps a plugin at 1024 keys and gives the
// guest no delete (universal-till internal/data/plugin_repo.go
// StorageMaxKeys), so a key per attempt would fill the quota. Only the
// last maxAttempts tenders are kept — a retry comes seconds or minutes
// after its timeout, never hundreds of sales later.

import (
	"encoding/json"
	"regexp"
)

const (
	attemptsKey = "attempts"
	maxAttempts = 8
)

type attemptEntry struct {
	ID  string `json:"id"`            // the till's authorize request id
	Ref string `json:"ref"`           // provider reference (PaymentIntent / client_transaction_id)
	Seq int    `json:"seq,omitempty"` // provider-side attempt counter for this id
	At  int64  `json:"at,omitempty"`  // unix seconds the provider request started
	// Reader the payment was sent to: a retry on another reader must stop the
	// prompt on this one. "" before v1.14.2.
	Reader string `json:"reader,omitempty"`
	Done   bool   `json:"done,omitempty"` // Ref ended for certain without a payment
}

// open: Ref may have taken money, so it must be looked up first.
func (e attemptEntry) open() bool { return e.Ref != "" && !e.Done }

// chargeDecline words a refusal of charge id given before its earlier try was
// looked up: while that one is open, the card may have paid, and the till frees
// the sale for cash on every other code. Both charge paths (reader, Tap to Pay).
func chargeDecline(kv kvStore, id, reason string) string {
	if e, _ := findAttempt(kv, id); e.open() {
		return errOutcomeUnknown
	}
	if e, had := findTapAttempt(kv, id); had && e.State != "declined" {
		return errOutcomeUnknown
	}
	return reason
}

func loadAttempts(kv kvStore) []attemptEntry {
	var list []attemptEntry
	_ = json.Unmarshal([]byte(kv.get(attemptsKey)), &list)
	return list
}

// storeIDRe: what goes into metadata ut_store (Stripe: values up to 500
// characters, docs.stripe.com/api/metadata). An id, never a name.
var storeIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// strictKV can tell "no value" from "could not read".
type strictKV interface {
	lookup(k string) (string, error)
}

func lookupKV(kv kvStore, k string) (string, error) {
	if s, ok := kv.(strictKV); ok {
		return s.lookup(k)
	}
	return kv.get(k), nil
}

// readAttempts is loadAttempts that reports a record it cannot read.
func readAttempts(kv kvStore) ([]attemptEntry, error) {
	raw, err := lookupKV(kv, attemptsKey)
	if err != nil || raw == "" {
		return nil, err
	}
	var list []attemptEntry
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, err
	}
	return list, nil
}

func findAttempt(kv kvStore, id string) (attemptEntry, bool) {
	if id == "" {
		return attemptEntry{}, false
	}
	for _, e := range loadAttempts(kv) {
		if e.ID == id {
			return e, true
		}
	}
	return attemptEntry{}, false
}

// putAttempt stores e (replacing any entry with its id), newest last,
// trimmed to maxAttempts. A no-op for an empty id (an older till sends none).
// The error is the host's refusal: no reader gets a payment without a record.
func putAttempt(kv kvStore, e attemptEntry) error {
	if e.ID == "" {
		return nil
	}
	list := make([]attemptEntry, 0, maxAttempts)
	for _, old := range loadAttempts(kv) {
		if old.ID != e.ID {
			list = append(list, old)
		}
	}
	list = append(list, e)
	if len(list) > maxAttempts {
		list = list[len(list)-maxAttempts:]
	}
	b, _ := json.Marshal(list)
	err := kv.put(attemptsKey, b)
	if err != nil {
		logf("stripe: could not save the attempt record (%v)", err)
	}
	return err
}
