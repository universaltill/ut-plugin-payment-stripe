package main

// Host-facing plumbing, untagged so `go test` covers it (ut-docs#6438). main.go
// (wasip1 only) wires the real host functions to these interfaces; the tests
// wire fakes that enforce the REAL host limits (1,024 storage keys, 128 B key,
// 64 KiB value; blob names, quota).

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// kvStore is plugin storage. put reports the host's refusal (for example -4
// when a NEW key would be the 1,025th): callers log it, never ignore it.
type kvStore interface {
	get(k string) string
	put(k string, v []byte) error
}

// blobStore is the blob:own file store (wasm_blob.go in universal-till).
// get reports found=false for "no such blob" and an error for anything else.
type blobStore interface {
	get(name string) (data []byte, found bool, err error)
	put(name string, b []byte) error
	del(name string) error
	list() (names []string, err error)
}

// logHook is set by main.go to the host's log_write; tests capture it.
var logHook func(msg string)

func logf(format string, args ...any) {
	if logHook != nil {
		logHook(fmt.Sprintf(format, args...))
	}
}

// readGrow calls a host read (which fills dst and returns the FULL length of
// the value) with a 4 KiB buffer and, if the value is longer, once more with a
// buffer of exactly that length. Values reach 64 KiB (the storage cap), so a
// fixed 4 KiB buffer silently dropped any larger one (ut-docs#6438).
func readGrow(call func(dst []byte) int32) (string, int32) {
	buf := make([]byte, 4096)
	n := call(buf)
	if n < 0 {
		return "", n
	}
	if int(n) > len(buf) {
		buf = make([]byte, n)
		n = call(buf)
		if n < 0 {
			return "", n
		}
		if int(n) > len(buf) {
			return "", -3 // it grew in between: not "no value"
		}
	}
	return string(buf[:n]), n
}

// overflowKV is the plugin's storage with a fallback: a till already at the
// host's 1,024-key cap cannot create ANY new key, so a write the storage
// refuses goes to the blob "kv2-<key>". That blob exists only while it is newer
// than storage, so it is read first: the older value must not hide it. (Up to
// v1.14.1 the blob was "kv-<key>" and read last; it still
// is.) It only ever carries the few fixed keys (last_txn, attempts).
const (
	fallbackBlob    = "kv2-"
	oldFallbackBlob = "kv-"
)

type overflowKV struct {
	raw   kvStore
	blobs blobStore
}

func (o overflowKV) get(k string) string {
	if o.blobs != nil {
		if b, found, err := o.blobs.get(fallbackBlob + k); err == nil && found {
			return string(b)
		}
	}
	if v := o.raw.get(k); v != "" || o.blobs == nil {
		return v
	}
	b, found, err := o.blobs.get(oldFallbackBlob + k)
	if err != nil || !found {
		return ""
	}
	return string(b)
}

// errBlobDenied: the till has not granted blob:own (host code -2).
var errBlobDenied = errors.New("permission blob:own not granted")

// fallbackRead is a fallback blob read for lookup. Without blob:own no fallback blob
// can have been written, so "not granted" counts as none.
func fallbackRead(b blobStore, name string) ([]byte, bool, error) {
	v, found, err := b.get(name)
	if errors.Is(err, errBlobDenied) {
		return nil, false, nil
	}
	return v, found, err
}

// lookup is get that reports a read the host refused.
func (o overflowKV) lookup(k string) (string, error) {
	if o.blobs != nil {
		if b, found, err := fallbackRead(o.blobs, fallbackBlob+k); err != nil || found {
			return string(b), err
		}
	}
	v, err := lookupKV(o.raw, k)
	if err != nil || v != "" || o.blobs == nil {
		return v, err
	}
	b, found, err := fallbackRead(o.blobs, oldFallbackBlob+k)
	if err != nil || !found {
		return "", err
	}
	return string(b), nil
}

func (o overflowKV) put(k string, v []byte) error {
	err := o.raw.put(k, v)
	if o.blobs == nil {
		return err
	}
	if err == nil {
		if o.blobs.del(fallbackBlob+k) == nil {
			return nil
		}
		if _, found, gerr := o.blobs.get(fallbackBlob + k); gerr != nil || !found {
			return nil // nothing hides the new value
		}
	}
	if berr := o.blobs.put(fallbackBlob+k, v); berr != nil {
		return fmt.Errorf("storage: %v; blob: %v", err, berr)
	}
	return nil
}

// hostCode words a host refusal for the log (universal-till wasm_hostfns.go:
// -2 is a permission the till has not granted).
func hostCode(rc int32, permission string) string {
	if rc == -2 {
		return "permission " + permission + " not granted (a manager grants it on the plugin's page)"
	}
	return fmt.Sprintf("host code %d", rc)
}

// origPayment is one leg of the original sale as core reports it on a refund
// (`original_payments`, ut-docs#6438 contract).
type origPayment struct {
	TransactionRef string `json:"transaction_ref"`
	Amount         int64  `json:"amount"`
	TipAmount      int64  `json:"tip_amount"`
	// RefundAmount is what core allocated to this leg (only sent with 2 or
	// more legs of the method); nil = absent, so 0 is distinguishable.
	RefundAmount *int64 `json:"refund_amount,omitempty"`
	// RefundedAmount is what this till has booked as refunded on this payment
	// before this refund; nil = the till does not say.
	RefundedAmount *int64 `json:"refunded_amount,omitempty"`
	// ReaderID is the reader the leg was paid on (ut-docs#6566): context only,
	// never used to route or validate a refund, which goes by TransactionRef.
	ReaderID string `json:"reader_id,omitempty"`
}

type eventPayload struct {
	Amount             int64    `json:"amount"`
	SaleID             string   `json:"sale_id"`
	OriginalSaleID     string   `json:"original_sale_id"`
	Currency           string   `json:"currency"`
	Reversal           bool     `json:"reversal"`
	AuthorizeRequestID string   `json:"authorize_request_id"`
	TransactionRef     string   `json:"transaction_ref"`
	ReaderID           string   `json:"reader_id"`     // ut-docs#6566: per-call reader (authorize)
	ReaderKind         string   `json:"reader_kind"`   // display only
	Op                 string   `json:"op"`            // payment.stripe.readers: "state"
	StoreID            string   `json:"store_id"`      // authorize: the till's shop id (proposed, not yet sent by a till)
	Kind               string   `json:"kind"`          // payment.stripe.status: authorize, capture or release
	Readers            []string `json:"readers"`       // payment.stripe.readers: refs to check
	LocationID         string   `json:"location_id"`   // payment.stripe.readers op "list": optional tml_ filter
	Email              string   `json:"email"`         // payment.stripe.receipt op "send"; authorize: receipt_email (never logged)
	Cart               *cartIn  `json:"cart"`          // payment.stripe.display op "show"
	TipPercents        []int    `json:"tip_percents"`  // payment.stripe.tipping op "apply" (else the setting)
	TipAmounts         []int64  `json:"tip_amounts"`   // .tipping op "apply": three fixed amounts, minor units
	TipSwitchAt        int64    `json:"tip_threshold"` // .tipping op "apply": below it amounts, from it percentages
	// TipEligible is the part of Amount tips are suggested on; nil = all of it.
	TipEligible *int64     `json:"tip_eligible_amount"`
	Inputs      []inputAsk `json:"inputs"`     // .inputs op "start"
	RequestID   string     `json:"request_id"` // .inputs: ties an answer to the question
	// Hold: authorise only, capture later (payment.stripe.capture/.release).
	Hold bool `json:"hold"`
	// Tip is the tip already inside Amount (core's own tip entry).
	Tip              int64         `json:"tip"`
	OriginalPayments []origPayment `json:"original_payments"`
	// ClosedRefunds: what a manager decided about earlier refunds of this sale
	// (.refund, a till with universal-till PR 3139).
	ClosedRefunds closedRefunds `json:"closed_refunds"`
	// Host-supplied short-lived credential for THIS call only (ADR-0260): never
	// stored, logged or echoed. HostMode is "test" or "live".
	HostCredential string `json:"host_credential"`
	HostMode       string `json:"host_mode"`
	// HostCredentialRequired: the shop's credential is the Stripe App, so a
	// call without a host credential must be refused, never served with the
	// stored (pasted) key (ADR-0260 s3/s6; review 2026-12-14 P1).
	HostCredentialRequired bool   `json:"host_credential_required"`
	EventID                string `json:"-"` // the event's own id, set by parseEvent
}

type event struct {
	ID      string       `json:"id"`
	Type    string       `json:"type"`
	Payload eventPayload `json:"payload"`
}

func parseEvent(raw []byte) event {
	var ev event
	_ = json.Unmarshal(raw, &ev)
	ev.Payload.TransactionRef = strings.TrimSpace(ev.Payload.TransactionRef)
	ev.Payload.EventID = ev.ID
	return ev
}

// maskRef shortens a provider reference for logs: the till log is shipped in
// diagnostics, and a full charge id has no business there (ut-docs#6438).
func maskRef(s string) string {
	if len(s) <= 6 {
		return "***"
	}
	return "..." + s[len(s)-4:]
}

// scrubRefs masks every id-like token (a provider id such as pi_..., re_...,
// a UUID or a long hex/alnum run) inside free text before it is logged, e.g. a
// provider error message that quotes the charge it refers to (ut-docs#6438).
func scrubRefs(s string) string {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return !(r == '_' || r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
	})
	for _, f := range fields {
		if len(f) >= 12 && strings.ContainsAny(f, "0123456789") {
			s = strings.ReplaceAll(s, f, maskRef(f))
		}
	}
	return s
}
