package main

// Refunds whose result is not known. Till v0.45.0 unlocks a sale on every decline
// code but refund_outcome_unknown, outcome_unknown and refund_partial, and the
// next try then has a new id, which is a second refund. So:
//   - a lost answer, a 5xx, a 409, a 429 or an unreadable answer is
//     outcome_unknown;
//   - the refund's id is written down BEFORE anything is sent and stays there
//     until the result is certain; without that record nothing is sent;
//   - while it stands, the next try of that id first reads Stripe's list of
//     refunds and sends nothing when that cannot be read
//     (docs.stripe.com/error-low-level: "Retrieve the relevant object"), and no
//     refusal from elsewhere (key revoked, till not connected) closes it;
//   - a refund with a NEW id is never answered from an older one, and it is sent
//     only when the older ones are settled (refundsettle.go).

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// The till's list of refusals (ut-docs payment-provider-contract.md "Refund:
// which answers are a refusal"); refundDenied: Stripe refused it for good,
// refundNotSent: nothing was sent.
const (
	declineRefundDenied  = "refund_denied"
	declineRefundNotSent = "refund_not_sent"
)

// refundCodes are the only codes a refund may leave the plugin with.
var refundCodes = map[string]bool{
	declineRefundDenied: true, declineRefundNotSent: true, declineRefundPartial: true, errOutcomeUnknown: true,
	"no_secret_key": true, declineInvalidKey: true, declineInvalidHostCredential: true,
	declineUnknownOriginal: true, declineTooManyLegs: true, declineInvalidRefundAmount: true,
}

const (
	openRefundsKey = "refunds_open"       // v1.14.1: one list in storage; only read and emptied now
	openRefundBlob = "refund-open-"       // + hash of the refund id: an openRefund
	marksSinceBlob = "refund-marks-since" // when this version made its first refund

	// An unmarked refund is only ours when an older version of the plugin made
	// it: before this version's first refund, give or take clockSlack between
	// the till's clock and Stripe's, and not longer than oldTryWindow before
	// this refund was first tried.
	clockSlack   = 24 * 3600
	oldTryWindow = 3 * 24 * 3600

	// A younger open refund may still be on its way: its record stays.
	inFlight = 10 * 60
)

// openRefund is the record of one refund that is not settled.
type openRefund struct {
	ID string `json:"id"`
	At int64  `json:"at"` // first tried
	// Last try: a request may still be on its way (0: At, before v1.16.2).
	Last int64    `json:"last,omitempty"`
	PIs  []string `json:"pis,omitempty"` // empty: not known
	// Sale is the sale it gives money back for ("" before v1.16.2, or not known):
	// a new refund on another card of that sale has to wait for it too.
	Sale string `json:"sale,omitempty"`
	// Broker refunds: Stripe's list cannot be read there, so the total that was
	// refunded before (nil: not readable) is compared with the total now.
	Broker bool   `json:"broker,omitempty"`
	Amount int64  `json:"amount,omitempty"`
	Before *int64 `json:"before,omitempty"`
	Sent   bool   `json:"sent,omitempty"` // the request may have left the till
	// Taken: Stripe refund id (or takenAll) -> id of the later refund that
	// v1.14.2 to v1.16.1 counted it as. Only read now: the till has booked that one.
	Taken map[string]string `json:"taken,omitempty"`
	// Void: the total showed that this broker refund was not made. It stays,
	// because the total cannot show that again after later refunds.
	Void bool `json:"void,omitempty"`
	// Clear: the same, for some of its payments so far.
	Clear []string `json:"clear,omitempty"`
	// Settled: the result is certain. Written before the record is deleted, so
	// that one that cannot be deleted is not taken for an open refund.
	Settled bool `json:"settled,omitempty"`

	blob string // set, without an ID, for a record that cannot be read
}

const takenAll = "*"

// refundBook records open refunds. Each has its own blob: blob_commit is
// atomic, so two refunds at once cannot lose each other's record, and a blob
// can be deleted, which a storage key cannot (universal-till wasm_blob.go).
type refundBook struct {
	kv    kvStore // only for the list v1.14.1 left
	blobs blobStore
}

// refundTry is what is known when a refund starts.
type refundTry struct {
	blocked    bool   // an older refund is not settled: this one is not sent
	reversal   string // set on a reversal: the id all its tries begin with
	rec        openRefund
	book       refundBook
	earlier    bool         // a try of the same id may have moved the money already
	marksSince int64        // 0: do not look for unmarked refunds
	others     []openRefund // not settled, on the same payment as far as known
}

// mustLook: this very id may have moved money, so only Stripe's list can say
// that it did not.
func (t refundTry) mustLook() bool {
	return t.earlier || t.marksSince > 0 && t.rec.At-oldTryWindow <= t.marksSince+clockSlack
}

// maybeOurs: r carries no mark, and an older version may have made it for this
// refund.
func (t refundTry) maybeOurs(r refundRow, amount int64) bool {
	return t.marksSince > 0 && r.Metadata[refundMetaKey] == "" && r.Amount == amount &&
		r.Created <= t.marksSince+clockSlack && r.Created >= t.rec.At-oldTryWindow
}

// madeBy returns the refund id in r's mark when r was made for the open refund
// o, else "". A record that cannot be read is known by its blob name.
func madeBy(r refundRow, o openRefund, pi string) string {
	id, ok := strings.CutPrefix(r.Metadata[refundMetaKey], "ut-refund-")
	if !ok {
		return ""
	}
	if s, leg := strings.CutSuffix(id, "-"+pi+"-"+strconv.FormatInt(r.Amount, 10)); leg {
		id = s
	} else if id, ok = strings.CutSuffix(id, "-"+pi); !ok {
		return ""
	}
	if id == o.ID || o.blob != "" && openBlobName(id) == o.blob {
		return id
	}
	return ""
}

// told: an older version counted what (a refund of o) as a later refund, and the
// till booked that one. Not when it is the refund running now.
func (o openRefund) told(what, id string) bool { return o.Taken[what] != "" && o.Taken[what] != id }

func openBlobName(id string) string {
	h := sha256.Sum256([]byte(id))
	return openRefundBlob + hex.EncodeToString(h[:20])
}

var (
	errNoBlobs = errors.New("no blob store")
	errDamaged = errors.New("damaged record")
)

func (b refundBook) read(name string) (o openRefund, found bool, err error) {
	if b.blobs == nil {
		return o, false, nil // writing then fails, so nothing is sent
	}
	raw, found, err := b.blobs.get(name)
	if err != nil || !found {
		return o, false, err
	}
	if json.Unmarshal(raw, &o) != nil {
		return openRefund{}, false, errDamaged
	}
	return o, true, nil
}

func (b refundBook) write(o openRefund) error {
	if b.blobs == nil {
		return errNoBlobs
	}
	raw, err := json.Marshal(o)
	if err != nil {
		return err
	}
	return b.blobs.put(openBlobName(o.ID), raw)
}

// oldList is v1.14.1's list: in storage, and in the fallback blob when storage
// refused a write (host.go overflowKV); either can be the newer one.
// errDamaged: any id may have been in it.
func (b refundBook) oldList() (ids []string, err error) {
	raws := []string{b.kv.get(openRefundsKey)}
	if b.blobs != nil {
		raw, _, err := b.blobs.get(oldFallbackBlob + openRefundsKey)
		if err != nil {
			return nil, err
		}
		raws = append(raws, string(raw))
	}
	for _, raw := range raws {
		var some []string
		if raw == "" {
			continue
		}
		if err := json.Unmarshal([]byte(raw), &some); err != nil {
			return nil, errDamaged
		}
		ids = append(ids, some...)
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

func (b refundBook) dropFromOldList(id string) {
	ids, err := b.oldList()
	if err != nil || !slices.Contains(ids, id) {
		return
	}
	raw, _ := json.Marshal(slices.DeleteFunc(ids, func(s string) bool { return s == id }))
	if b.kv.put(openRefundsKey, raw) == nil && b.blobs != nil {
		_ = b.blobs.del(oldFallbackBlob + openRefundsKey)
	}
}

// find returns the record of id. A damaged one counts as open. err: the storage
// did not answer, so it is not known whether there is one.
func (b refundBook) find(id string) (o openRefund, open bool, err error) {
	unread := openRefund{ID: id, At: nowFn().Unix(), Sent: true}
	o, found, err := b.read(openBlobName(id))
	switch {
	case err == errDamaged:
		return unread, true, nil
	case found || err != nil:
		return o, found && !o.Settled && !o.Void, err
	}
	ids, err := b.oldList()
	if err == errDamaged {
		return unread, true, nil
	}
	return unread, slices.Contains(ids, id), err
}

func (b refundBook) isOpen(id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	_, open, err := b.find(id)
	return open, err
}

// others lists the other open refunds that may be on one of rec's payments or
// belong to its sale. A reader refund and a Tap to Pay one meet by the sale only. A record that cannot be read, or that names no payment, is
// one on an unknown payment: it must not stop every refund of the shop.
func (b refundBook) others(rec openRefund) (out []openRefund, err error) {
	names, err := b.blobs.list()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{rec.ID: true}
	add := func(o openRefund) {
		same := slices.ContainsFunc(o.PIs, func(pi string) bool { return slices.Contains(rec.PIs, pi) })
		same = o.Broker == rec.Broker && (same || len(o.PIs) == 0 && !o.Broker) || rec.Sale != "" && o.Sale == rec.Sale
		if !seen[o.ID] && !o.Settled && !o.Void && same {
			out = append(out, o)
		}
		seen[o.ID] = true
	}
	for _, name := range names {
		if !strings.HasPrefix(name, openRefundBlob) || name == openBlobName(rec.ID) {
			continue
		}
		o, found, err := b.read(name)
		if err != nil {
			logf("stripe: an open refund cannot be read (%v)", err)
			out = append(out, openRefund{blob: name})
		} else if found {
			add(o)
		}
	}
	ids, err := b.oldList()
	if err != nil && err != errDamaged {
		return nil, err
	}
	for _, id := range ids {
		add(openRefund{ID: id})
	}
	return out, nil
}

// begin writes rec down before anything is sent. A decline means that nothing
// may be sent: refund_not_sent when it is certainly the first try,
// outcome_unknown when the record cannot be read, because an earlier try may
// then be open.
func (b refundBook) begin(rec openRefund) (refundTry, string) {
	if rec.ID == "" {
		return refundTry{}, "" // no id, so no retry either
	}
	old, open, err := b.find(rec.ID)
	if err != nil {
		logf("stripe: cannot read the open refunds (%v), nothing sent", err)
		return refundTry{}, errOutcomeUnknown
	}
	now := nowFn().Unix()
	rec.At, rec.Last = now, now
	if open {
		if len(old.PIs) == 0 { // from v1.14.1's list, or damaged
			old.PIs, old.Broker = rec.PIs, rec.Broker
		}
		old.Sale = firstNonEmpty(old.Sale, rec.Sale)
		rec = old
		rec.Last = now
		if err := b.write(rec); err != nil { // a full store does not stop the retry
			logf("stripe: cannot note the time of this try (%v)", err)
		}
	} else if err := b.write(rec); err != nil {
		logf("stripe: cannot write the refund down (%v), nothing sent", err)
		return refundTry{}, declineRefundNotSent
	}
	others, err := b.others(rec)
	if err != nil {
		logf("stripe: cannot read the other open refunds (%v), nothing sent", err)
		if open {
			return refundTry{}, errOutcomeUnknown
		}
		b.end(rec.ID)
		return refundTry{}, declineRefundNotSent
	}
	return refundTry{rec: rec, book: b, earlier: open, marksSince: b.marksSince(now), others: others}, ""
}

// marksSince is when this version made its first refund; now when that cannot
// be read, which is the careful answer.
func (b refundBook) marksSince(now int64) int64 {
	raw, found, err := b.blobs.get(marksSinceBlob)
	if at, perr := strconv.ParseInt(string(raw), 10, 64); found && perr == nil && at <= now {
		return at
	} // later than now: the till's clock was ahead then
	if err == nil {
		_ = b.blobs.put(marksSinceBlob, []byte(strconv.FormatInt(now, 10)))
	}
	return now
}

// end closes id: its result is certain.
func (b refundBook) end(id string) {
	if id == "" || b.blobs == nil {
		return
	}
	werr := b.write(openRefund{ID: id, Settled: true})
	if _, err := b.oldList(); err != nil && werr == nil {
		return // the mark must stay: that list may still name id
	}
	if err := b.blobs.del(openBlobName(id)); err != nil {
		logf("stripe: cannot remove a refund record (%v), marked: %v", err, werr == nil)
	}
	b.dropFromOldList(id)
}

// run makes one refund. do must prove any answer but outcome_unknown when an
// earlier try is open.
func (b refundBook) run(rec openRefund, do func(t refundTry) (refID, decline string)) (string, string) {
	t, decline := b.begin(rec)
	if decline != "" {
		return "", decline
	}
	ref, reason := do(t)
	if reason != errOutcomeUnknown && reason != declineRefundPartial {
		b.end(rec.ID)
	}
	return ref, reason
}

// newOpenRefund is the record of p, with the payments core named.
func newOpenRefund(p eventPayload) openRefund {
	o := openRefund{ID: p.EventID, Sale: p.OriginalSaleID}
	for _, l := range p.OriginalPayments {
		if l.TransactionRef != "" && !slices.Contains(o.PIs, l.TransactionRef) {
			o.PIs = append(o.PIs, l.TransactionRef)
		}
	}
	return o
}

// decline words a decline of refund id for the till: a refusal from outside run
// does not close a refund that may have been made, and a code the till does not
// know is never sent, because an older till would unlock the sale on it.
func (b refundBook) decline(id, reason string) string {
	if reason == declineRefundPartial {
		return reason
	}
	if open, err := b.isOpen(id); open || err != nil || !refundCodes[reason] {
		return errOutcomeUnknown
	}
	return reason
}

// refundRow is a refund as Stripe returns it (docs.stripe.com/api/refunds/object).
type refundRow struct {
	ID       string            `json:"id"`
	Status   string            `json:"status"`
	Amount   int64             `json:"amount"`
	Created  int64             `json:"created"`
	Metadata map[string]string `json:"metadata"`
}

// refundMetaKey carries our Idempotency-Key on the refund, so it can still be
// found after Stripe forgot the key (24 hours or more).
const refundMetaKey = "ut_refund_key"

// refundVerdict words a refund's status: "" = the money is on its way back.
func refundVerdict(status string) string {
	switch status {
	case "succeeded", "pending":
		return ""
	case "failed", "canceled":
		return declineRefundDenied
	}
	return errOutcomeUnknown // requires_action or a new status: made, not finished
}

// done: the money went back; false also for pending and a status nobody knows.
func (r refundRow) done() bool { return r.Status == "succeeded" }

// listRefunds reads Stripe's list of refunds of pi. nil: it cannot be read, or
// not all of it. A row without an id or an amount is one that cannot be read.
func listRefunds(api stripeAPI, pi string) (rows []refundRow, status int, ok bool) {
	body, status, ok := api.call("GET", "/v1/refunds?limit=100&payment_intent="+url.QueryEscape(pi), "", "")
	var list struct {
		Data *[]refundRow `json:"data"`
		More bool         `json:"has_more"`
	}
	if !ok || status != 200 || json.Unmarshal(body, &list) != nil || list.Data == nil || list.More ||
		slices.ContainsFunc(*list.Data, func(r refundRow) bool { return r.ID == "" || r.Amount <= 0 }) {
		return nil, status, ok
	}
	return append([]refundRow{}, *list.Data...), status, ok
}

// findRefund looks for a refund made under idem. A reason means that nothing may be sent: outcome_unknown
// when this id may have moved money and Stripe's list cannot settle it.
func findRefund(api stripeAPI, pi string, amount int64, idem string, t refundTry) (row refundRow, found bool, reason string) {
	list, status, ok := listRefunds(api, pi)
	if ok && !t.earlier && status == 401 {
		return refundRow{}, false, declineInvalidKey // nothing was ever sent for this id
	}
	if !t.mustLook() || ok && !t.earlier && status == 403 {
		// 403: the refund would be refused too, write permission includes read
		// (docs.stripe.com/keys/restricted-api-keys).
		reason = declineRefundNotSent
	} else {
		reason = errOutcomeUnknown
	}
	if list == nil {
		return refundRow{}, false, reason
	}
	for _, r := range list {
		if r.Metadata[refundMetaKey] == idem {
			return r, true, ""
		}
	}
	for _, r := range list {
		// A manager's Retry of a reversal has a new id by design
		// ("reversal:<authorize id>:<n>") and is the same refund.
		if t.reversal != "" && refundVerdict(r.Status) != declineRefundDenied && t.sameReversal(r, pi) {
			return r, true, ""
		}
	}
	if t.blocked {
		if t.earlier {
			return refundRow{}, false, errOutcomeUnknown
		}
		return refundRow{}, false, declineRefundNotSent
	}
	for _, r := range list {
		if t.maybeOurs(r, amount) {
			return refundRow{}, false, errOutcomeUnknown
		}
	}
	return refundRow{}, false, ""
}
