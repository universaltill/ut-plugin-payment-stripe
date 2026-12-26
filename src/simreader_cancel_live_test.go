//go:build stripelive

package main

// Cancel during "Pay again", against Stripe TEST mode with a simulated S700
// (same key guard and client as simreader_live_test.go). The simulated card is
// always presented as soon as a payment reaches the reader, so a new try that
// ignores the cancel takes the card.

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

// openTry puts a real payment on the reader and leaves it there, on record, as
// a try whose answer was lost.
func openTry(t *testing.T, api *liveStripe, kv kvStore, cur, reader, req string) string {
	t.Helper()
	body, st, ok := api.call("POST", "/v1/payment_intents", "amount=1300&currency="+cur+
		"&payment_method_types[]=card_present&capture_method=automatic&metadata[ut_request_id]="+url.QueryEscape(req), "ut-"+req+"-0")
	var pi struct {
		ID string `json:"id"`
	}
	if !ok || st != 200 || json.Unmarshal(body, &pi) != nil || !validPIRef(pi.ID) {
		t.Fatalf("first payment: %s", errSummary(body, st))
	}
	if body, st, ok := api.call("POST", "/v1/terminal/readers/"+reader+"/process_payment_intent", "payment_intent="+pi.ID, "ut-proc-"+pi.ID); !ok || st != 200 {
		t.Fatalf("first payment to the reader: %s", errSummary(body, st))
	}
	if err := putAttempt(kv, attemptEntry{ID: req, Ref: pi.ID, Reader: reader, At: time.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	return pi.ID
}

// received is what Stripe took for pi.
func received(t *testing.T, api *liveStripe, pi string) (string, int64) {
	t.Helper()
	var p struct {
		Status   string `json:"status"`
		Received int64  `json:"amount_received"`
	}
	getJSON(t, api, "/v1/payment_intents/"+pi, "", &p)
	return p.Status, p.Received
}

func TestSimulatedCancelDuringPayAgain(t *testing.T) {
	api, key := liveAPI(t)
	captureLiveLogs(t, key)
	runID := fmt.Sprintf("cn%d", time.Now().UnixNano())
	cur := accountCurrency(t, api)
	loc := liveLocation(t, api)
	sweepStaleReaders(t, api, loc)
	reader := registerSimS700(t, api, loc, runID)

	// watch runs hook once, after Stripe answered the first call that matches.
	type watched struct {
		stripeAPI
		calls   []string
		created string
	}
	payAgain := func(t *testing.T, req, match string, hook func(kv kvStore)) (outcome, *watched, string) {
		t.Helper()
		kv := memKV{}
		old := openTry(t, api, kv, cur, reader, req)
		w := &watched{stripeAPI: api}
		done := false
		c := liveCharger(callFunc(func(m, p, form, idem string) ([]byte, int, bool) {
			b, st, ok := w.stripeAPI.call(m, p, form, idem)
			line := strings.ReplaceAll(strings.ReplaceAll(m+" "+p, old, "OLD"), reader, "READER")
			w.calls = append(w.calls, line)
			if m == "POST" && p == "/v1/payment_intents" {
				var pi struct {
					ID string `json:"id"`
				}
				_ = json.Unmarshal(b, &pi)
				w.created = pi.ID
			}
			if !done && hook != nil && line == match {
				done = true
				hook(kv)
			}
			return b, st, ok
		}), kv, key, cur, reader, req, 1300)
		out := c.run()
		if hook != nil && !done {
			t.Fatalf("the cancel was never sent (calls %v)", w.calls)
		}
		return out, w, old
	}
	press := func(kv kvStore, req string) {
		if m := cancelAnswer(api, kv, eventPayload{AuthorizeRequestID: req}, time.Now()); !answerOK(m) {
			t.Errorf("cancel answered %s", m)
		}
	}

	for i, at := range []string{
		"GET /v1/payment_intents/OLD",
		"POST /v1/terminal/readers/READER/cancel_action",
		"POST /v1/payment_intents/OLD/cancel",
	} {
		t.Run("cancel after "+at, func(t *testing.T) {
			req := fmt.Sprintf("%s-c%d", runID, i)
			out, w, old := payAgain(t, req, at, func(kv kvStore) { press(kv, req) })
			if out.approved || out.reason != declineCancelled || !out.notCharged {
				t.Errorf("approved=%v reason=%q notCharged=%v", out.approved, out.reason, out.notCharged)
			}
			for _, l := range w.calls {
				if strings.HasSuffix(l, "/process_payment_intent") {
					t.Errorf("the new payment was sent to the reader")
				}
			}
			for name, pi := range map[string]string{"old": old, "new": w.created} {
				st, got := received(t, api, pi)
				t.Logf("%s payment at Stripe: %s, received %d", name, st, got)
				if st != "canceled" || got != 0 {
					t.Errorf("%s payment: %s, received %d", name, st, got)
				}
			}
			if rs := readerStates(api, []string{reader}); len(rs) != 1 || rs[0].State != "ready" {
				t.Errorf("reader %+v", rs)
			}
		})
	}

	t.Run("a cancel sent before Pay again leaves it alone", func(t *testing.T) {
		kv := memKV{}
		req := runID + "-before"
		old := openTry(t, api, kv, cur, reader, req)
		press(kv, req)
		out := liveCharger(api, kv, key, cur, reader, req, 1300).run()
		if !out.approved || out.authCode == old {
			t.Fatalf("approved=%v reason=%q", out.approved, out.reason)
		}
		st, got := received(t, api, old)
		st2, got2 := received(t, api, out.authCode)
		t.Logf("old: %s, received %d; new: %s, received %d", st, got, st2, got2)
		if st != "canceled" || got != 0 || st2 != "succeeded" || got2 != 1300 {
			t.Errorf("want only the new payment paid")
		}
	})

	t.Run("no cancel: Pay again takes one payment", func(t *testing.T) {
		out, _, old := payAgain(t, runID+"-none", "", nil)
		if !out.approved {
			t.Fatalf("reason=%q", out.reason)
		}
		if st, got := received(t, api, old); st != "canceled" || got != 0 {
			t.Errorf("old payment: %s, received %d", st, got)
		}
	})

	t.Run("the earlier card was taken: the cancel does not hide it", func(t *testing.T) {
		kv := memKV{}
		req := runID + "-paid"
		old := openTry(t, api, kv, cur, reader, req)
		if b, st, ok := api.call("POST", "/v1/test_helpers/terminal/readers/"+reader+"/present_payment_method", "", ""); !ok || st != 200 {
			t.Fatalf("present: %s", errSummary(b, st))
		}
		created := false
		out := liveCharger(callFunc(func(m, p, form, idem string) ([]byte, int, bool) {
			if m == "GET" && p == "/v1/payment_intents/"+old {
				press(kv, req)
			}
			created = created || m == "POST" && p == "/v1/payment_intents"
			return api.call(m, p, form, idem)
		}), kv, key, cur, reader, req, 1300).run()
		if !out.approved || out.authCode != old || created {
			t.Errorf("approved=%v reason=%q same=%v created=%v", out.approved, out.reason, out.authCode == old, created)
		}
	})
}

type callFunc func(method, path, form, idem string) ([]byte, int, bool)

func (f callFunc) call(method, path, form, idem string) ([]byte, int, bool) {
	return f(method, path, form, idem)
}
