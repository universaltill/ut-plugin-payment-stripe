//go:build !wasip1

package main

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

// A payment whose reference is not on record must never reach a reader: after a
// lost answer the next try would not find it, and the till would free the sale.

type refusingKV struct{ memKV }

func (refusingKV) put(string, []byte) error { return errors.New("host code -3") }

func TestAPaymentThatCannotBeRecordedNeverReachesTheReader(t *testing.T) {
	for name, c := range map[string]struct {
		cancel oneAnswer
		want   string
	}{"cancelled": {oneAnswer{200, `{"status":"canceled"}`}, declineStartFailed}, "cancel lost": {oneAnswer{-1, ""}, errOutcomeUnknown}} {
		clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
		api := &oneStripe{answers: map[string]oneAnswer{
			"POST /v1/payment_intents": {200, `{"id":"pi_1"}`}, "POST /v1/payment_intents/pi_1/cancel": c.cancel,
			getPI: {200, `{"id":"pi_1","status":"requires_payment_method"}`}, "POST /v1/terminal": {200, "{}"}}}
		ch := terminalCharger{api: api, clk: clk, kv: refusingKV{memKV{}}, sk: "sk_live_x", currency: "gbp", readerID: "tmr_1", requestID: "att-1", amount: 1250, start: clk.t}
		if out := ch.run(); out.approved || out.reason != c.want {
			t.Errorf("%s: %+v", name, out)
		}
		if strings.Contains(strings.Join(api.calls, " "), "/v1/terminal/") {
			t.Errorf("%s: calls %v", name, api.calls)
		}
	}
}

// ---- simulated sales with failing writes, lost answers and killed calls ----

type killed struct{}

type flakyKV struct {
	memKV
	r *rand.Rand
}

func (k flakyKV) put(key string, v []byte) error {
	if k.r.Float64() < 0.3 {
		return errors.New("host code -3")
	}
	return k.memKV.put(key, v)
}

// saleStripe is one account and one reader. The customer may tap at any moment
// while the reader shows a payment.
type saleStripe struct {
	r        *rand.Rand
	clk      *fakeClock
	kills    bool
	byKey    map[string]string // Idempotency-Key -> PaymentIntent
	status   map[string]string
	onReader string
}

func (s *saleStripe) customer() {
	if s.onReader != "" && s.status[s.onReader] == "requires_payment_method" && s.r.Float64() < 0.15 {
		s.status[s.onReader], s.onReader = "succeeded", ""
	}
}

func (s *saleStripe) call(method, path, _, idem string) ([]byte, int, bool) {
	s.clk.sleep(300 * time.Millisecond)
	s.customer()
	if s.kills && s.r.Float64() < 0.03 {
		panic(killed{})
	}
	if s.r.Float64() < 0.05 { // never arrived
		return nil, 0, false
	}
	body, code := s.handle(method, path, idem)
	s.customer()
	if s.kills && s.r.Float64() < 0.03 {
		panic(killed{})
	}
	if s.r.Float64() < 0.1 { // carried out, the answer is lost
		return nil, 0, false
	}
	return []byte(body), code, true
}

func (s *saleStripe) handle(method, path, idem string) (string, int) {
	parts := strings.Split(path, "/")
	pi := func(id string) string { return fmt.Sprintf(`{"id":%q,"status":%q}`, id, s.status[id]) }
	switch {
	case path == "/v1/payment_intents":
		if s.byKey[idem] == "" {
			s.byKey[idem] = fmt.Sprintf("pi_%d", len(s.byKey)+1)
			s.status[s.byKey[idem]] = "requires_payment_method"
		}
		return pi(s.byKey[idem]), 200
	case strings.HasSuffix(path, "/process_payment_intent"):
		id := strings.TrimPrefix(idem, "ut-proc-")
		if s.status[id] != "requires_payment_method" {
			return `{"error":{"code":"payment_intent_unexpected_state"}}`, 400
		}
		s.onReader = id
		return "{}", 200
	case strings.HasSuffix(path, "/cancel_action"):
		s.onReader = ""
		return "{}", 200
	case strings.HasSuffix(path, "/cancel"):
		if s.status[parts[3]] == "succeeded" {
			return `{"error":{"code":"payment_intent_unexpected_state"}}`, 400
		}
		s.status[parts[3]] = "canceled"
		return pi(parts[3]), 200
	case method == "GET" && strings.HasPrefix(path, "/v1/payment_intents/"):
		return pi(parts[3]), 200
	}
	return "{}", 200
}

// oneTry is one Pay; "killed" when the till stopped the call.
func oneTry(c terminalCharger, clk *fakeClock) (verdict string) {
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(killed); !ok {
				panic(p)
			}
			verdict = "killed"
		}
	}()
	c.start = clk.t
	if out := c.run(); out.approved {
		return "paid"
	} else {
		return out.reason
	}
}

func TestNoSimulatedSaleIsFreedAlthoughPaid(t *testing.T) {
	for _, kills := range []bool{false, true} {
		freed := 0
		for seed := range uint64(20000) {
			r := rand.New(rand.NewPCG(seed, 1))
			clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
			s := &saleStripe{r: r, clk: clk, kills: kills, byKey: map[string]string{}, status: map[string]string{}}
			c := terminalCharger{api: s, clk: clk, kv: flakyKV{memKV{}, r}, sk: "sk_live_x", currency: "gbp", readerID: "tmr_1", requestID: "att-1", amount: 1250}
			for range 6 {
				v := oneTry(c, clk)
				if v == "paid" {
					break
				}
				if v == "killed" || v == errOutcomeUnknown {
					s.customer()
					continue // the till keeps the sale locked and asks again
				}
				freed++
				open := s.onReader != "" && s.status[s.onReader] == "requires_payment_method"
				if open || strings.Contains(fmt.Sprint(s.status), "succeeded") {
					t.Fatalf("kills %v, seed %d: freed with %q, reader shows %q, payments %v", kills, seed, v, s.onReader, s.status)
				}
			}
		}
		if freed < 1000 {
			t.Errorf("kills %v: only %d refusals, the simulation proves nothing", kills, freed)
		}
	}
}

// The retry cannot read the record, and the same Idempotency-Key gives back the
// payment of the first try, which is on the reader and may be paid.
func TestARetryWithoutStorageNeverFreesThePaymentOfTheFirstTry(t *testing.T) {
	for _, c := range []struct {
		name   string
		pi     oneAnswer
		cancel oneAnswer
		want   outcome
	}{
		{"paid", oneAnswer{200, paidBody}, oneAnswer{400, `{"error":{"code":"payment_intent_unexpected_state"}}`}, outcome{approved: true}},
		{"cancelled now", oneAnswer{200, `{"id":"pi_1","status":"requires_payment_method"}`}, oneAnswer{200, `{"status":"canceled"}`}, outcome{reason: declineStartFailed}},
		{"not known", oneAnswer{500, "{}"}, oneAnswer{-1, ""}, outcome{reason: errOutcomeUnknown}},
	} {
		clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
		api := &oneStripe{answers: map[string]oneAnswer{
			"POST /v1/payment_intents": {200, `{"id":"pi_1","status":"requires_payment_method"}`}, "POST /v1/payment_intents/pi_1/cancel": c.cancel,
			getPI: c.pi, "POST /v1/terminal": {200, "{}"}}}
		ch := terminalCharger{api: api, clk: clk, kv: refusingKV{memKV{}}, sk: "sk_live_x", currency: "gbp", readerID: "tmr_1", requestID: "att-1", amount: 1250, start: clk.t}
		out := ch.run()
		if out.approved != c.want.approved || out.reason != c.want.reason {
			t.Errorf("%s: %+v", c.name, out)
		}
		if strings.Contains(strings.Join(api.calls, " "), "process_payment_intent") {
			t.Errorf("%s: sent to the reader", c.name)
		}
	}
}

// ut_store: the shop's id, when the till sends one, so that the card money
// check can tell shops on one Stripe account apart. Never a name.
func TestThePaymentCarriesTheShopID(t *testing.T) {
	for id, want := range map[string]string{
		"3f2a9c1e-7b4d-4e8a-9f00-123456789abc": "metadata[ut_store]=3f2a9c1e-7b4d-4e8a-9f00-123456789abc",
		"":                                     "",
		"A Shop Name":                          "",
		strings.Repeat("a", 65):                "",
	} {
		clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
		rec := &formStripe{}
		c := terminalCharger{api: rec, clk: clk, kv: memKV{}, sk: "sk_live_x", currency: "gbp", readerID: "tmr_1", requestID: "att-1", amount: 1250, start: clk.t, storeID: id}
		c.run()
		if want == "" && strings.Contains(rec.form, "ut_store") || want != "" && !strings.Contains(rec.form, want) {
			t.Errorf("%q: %s", id, rec.form)
		}
	}
}
