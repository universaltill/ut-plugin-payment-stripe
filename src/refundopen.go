package main

// Refunds whose result is not known. The till unlocks a sale on every decline
// code but refund_outcome_unknown, outcome_unknown and refund_partial, and the
// next try then has a new id, which is a second refund. So:
//   - a lost answer, a 5xx, a 409, a 429 or an unreadable answer is
//     outcome_unknown;
//   - the refund's id is written down BEFORE anything is sent and stays there
//     until the result is certain; without that record nothing is sent;
//   - while it stands, the next try of that id first reads Stripe's list of
//     refunds and sends nothing when that cannot be read
//     (docs.stripe.com/error-low-level: "Retrieve the relevant object"), and no
//     refusal from elsewhere (key revoked, till not connected) closes it.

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

const (
	declineRefundNotRecorded = "refund_not_recorded" // nothing was sent

	openRefundsKey = "refunds_open"       // v1.14.1: one list in storage; only read and emptied now
	openRefundBlob = "refund-open-"       // + hash of the refund id: when it was first tried
	marksSinceBlob = "refund-marks-since" // when this version made its first refund

	// An unmarked refund is only ours when an older version of the plugin made
	// it: before this version's first refund, give or take clockSlack between
	// the till's clock and Stripe's, and not longer than oldTryWindow before
	// this refund was first tried.
	clockSlack   = 24 * 3600
	oldTryWindow = 30 * 24 * 3600
)

// refundBook records open refunds. Each has its own blob: blob_commit is
// atomic, so two refunds at once cannot lose each other's record, and a blob
// can be deleted, which a storage key cannot (universal-till wasm_blob.go).
type refundBook struct {
	kv    kvStore // only for the list v1.14.1 left
	blobs blobStore
}

// refundTry is what is known when a refund starts.
type refundTry struct {
	earlier    bool  // a try of the same id may have moved the money already
	at         int64 // when this id was first tried
	marksSince int64 // 0: do not look for unmarked refunds
}

// look: Stripe's list must be read before anything is sent.
func (t refundTry) look() bool {
	return t.earlier || t.marksSince > 0 && t.at-oldTryWindow <= t.marksSince+clockSlack
}

// maybeOurs: r carries no mark, and an older version may have made it for this
// refund.
func (t refundTry) maybeOurs(r refundRow, amount int64) bool {
	return t.marksSince > 0 && r.Metadata[refundMetaKey] == "" && r.Amount == amount &&
		r.Created <= t.marksSince+clockSlack && r.Created >= t.at-oldTryWindow
}

func openBlobName(id string) string {
	h := sha256.Sum256([]byte(id))
	return openRefundBlob + hex.EncodeToString(h[:20])
}

var errNoBlobs = errors.New("no blob store")

// readTime reads a blob holding a unix time.
func (b refundBook) readTime(name string) (at int64, found bool, err error) {
	if b.blobs == nil {
		return 0, false, nil // writing then fails, so nothing is sent
	}
	raw, found, err := b.blobs.get(name)
	if err != nil || !found {
		return 0, false, err
	}
	at, err = strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	return at, err == nil, err
}

func (b refundBook) writeTime(name string, at int64) error {
	if b.blobs == nil {
		return errNoBlobs
	}
	return b.blobs.put(name, []byte(strconv.FormatInt(at, 10)))
}

func (b refundBook) oldList() (ids []string, err error) {
	if raw := b.kv.get(openRefundsKey); raw != "" {
		err = json.Unmarshal([]byte(raw), &ids)
	}
	return ids, err
}

// find reports when id was first tried, if it is open. err: not known.
func (b refundBook) find(id string) (at int64, open bool, err error) {
	if at, open, err = b.readTime(openBlobName(id)); open || err != nil {
		return at, open, err
	}
	ids, err := b.oldList()
	return nowFn().Unix(), slices.Contains(ids, id), err
}

func (b refundBook) isOpen(id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	_, open, err := b.find(id)
	return open, err
}

// begin writes id down before anything is sent. A decline means that nothing
// may be sent: refund_not_recorded when it is certainly the first try,
// outcome_unknown when the record cannot be read, because an earlier try may
// then be open.
func (b refundBook) begin(id string) (refundTry, string) {
	if id == "" {
		return refundTry{}, "" // no id, so no retry either
	}
	at, open, err := b.find(id)
	if err != nil {
		logf("stripe: cannot read the open refunds (%v), nothing sent", err)
		return refundTry{}, errOutcomeUnknown
	}
	now := nowFn().Unix()
	if !open {
		at = now
		if err := b.writeTime(openBlobName(id), at); err != nil {
			logf("stripe: cannot write the refund down (%v), nothing sent", err)
			return refundTry{}, declineRefundNotRecorded
		}
	}
	since, found, err := b.readTime(marksSinceBlob)
	if !found {
		since = now // also when it cannot be read: the careful answer
		if err == nil {
			_ = b.writeTime(marksSinceBlob, since)
		}
	}
	return refundTry{earlier: open, at: at, marksSince: since}, ""
}

// end closes id: its result is certain. A record that cannot be removed keeps
// the refund open, which is safe.
func (b refundBook) end(id string) {
	if id == "" || b.blobs == nil {
		return
	}
	if err := b.blobs.del(openBlobName(id)); err != nil {
		logf("stripe: cannot remove a refund record (%v)", err)
	}
	if ids, err := b.oldList(); err == nil && slices.Contains(ids, id) {
		raw, _ := json.Marshal(slices.DeleteFunc(ids, func(s string) bool { return s == id }))
		_ = b.kv.put(openRefundsKey, raw)
	}
}

// run makes one refund. do must prove any answer but outcome_unknown when an
// earlier try is open.
func (b refundBook) run(id string, do func(t refundTry) (refID, decline string)) (string, string) {
	t, decline := b.begin(id)
	if decline != "" {
		return "", decline
	}
	ref, reason := do(t)
	if reason != errOutcomeUnknown && reason != declineRefundPartial {
		b.end(id)
	}
	return ref, reason
}

// decline words a decline of refund id: a refusal from outside run does not
// close a refund that may have been made.
func (b refundBook) decline(id, reason string) string {
	if open, err := b.isOpen(id); reason != declineRefundPartial && (open || err != nil) {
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
		return "refund_failed"
	}
	return errOutcomeUnknown // requires_action or a new status: made, not finished
}

// findRefund looks for a refund made under idem. reason is outcome_unknown when
// Stripe's list cannot settle it: not readable, or a refund an older version
// may have made for this one.
func findRefund(api stripeAPI, pi string, amount int64, idem string, t refundTry) (row refundRow, found bool, reason string) {
	body, status, ok := api.call("GET", "/v1/refunds?limit=100&payment_intent="+url.QueryEscape(pi), "", "")
	if ok && !t.earlier && (status == 401 || status == 403) {
		// Nothing was ever sent for this id, and the refund would be refused too:
		// write permission includes read (docs.stripe.com/keys/restricted-api-keys).
		return refundRow{}, false, apiReason(status, body)
	}
	var list struct {
		Data *[]refundRow `json:"data"`
	}
	if !ok || status != 200 || json.Unmarshal(body, &list) != nil || list.Data == nil {
		return refundRow{}, false, errOutcomeUnknown
	}
	for _, r := range *list.Data {
		if r.Metadata[refundMetaKey] == idem {
			return r, true, ""
		}
	}
	for _, r := range *list.Data {
		if t.maybeOurs(r, amount) {
			return refundRow{}, false, errOutcomeUnknown
		}
	}
	return refundRow{}, false, ""
}
