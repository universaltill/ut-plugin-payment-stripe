//go:build !wasip1

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/tetratelabs/wazero/sys"
)

// main.go and tap.go exist only in the WASI build, so `go test` cannot see
// them. This runs the real module, one event per instance as the till does,
// against a fake host (names and codes: universal-till wasm_hostfns.go).
type wasmHost struct {
	t        *testing.T
	rt       wazero.Runtime
	mod      wazero.CompiledModule
	settings map[string]string
	kv       map[string]string
	kvFails  bool  // storage_set refuses
	kvGetRC  int32 // storage_get answers this host code when not 0
	blobRC   int32 // blob_get_open answers this host code when not 0
	blobs    *fakeBlobs
	stripe   *ledgerStripe
	charges  stripeAPI // answers instead of stripe when set
	clock    int64     // nanoseconds; a sleep only moves it
	brokerRC int32
	broker   string        // the broker's answer when brokerRC is 0
	session  string        // its answer to session_status
	tap      func() string // the card sheet's answer; nil: not permitted
	brokered int

	answer string // what the last call printed

	puts  map[int32]*bytes.Buffer
	names map[int32]string
	reads map[int32]*bytes.Reader
	next  int32
}

func (h *wasmHost) now() int64 {
	h.clock += 1000
	return 1_800_000_000_000_000_000 + h.clock
}

func newWasmHost(t *testing.T) *wasmHost {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "plugin.wasm")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	code, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	h := &wasmHost{t: t, settings: map[string]string{"stripe_secret_key": "sk_test_x"}, session: `{"refunded_minor":0}`, kv: map[string]string{}, blobs: newFakeBlobs(),
		stripe: newLedger(map[string]int64{"pi_A": 1250}), puts: map[int32]*bytes.Buffer{}, names: map[int32]string{}, reads: map[int32]*bytes.Reader{}}
	ctx := context.Background()
	h.rt = wazero.NewRuntime(ctx)
	t.Cleanup(func() { _ = h.rt.Close(ctx) })
	wasi_snapshot_preview1.MustInstantiate(ctx, h.rt)
	h.hostModule(ctx)
	if h.mod, err = h.rt.CompileModule(ctx, code); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *wasmHost) hostModule(ctx context.Context) {
	get := func(m api.Module, p, n uint32) string { b, _ := m.Memory().Read(p, n); return string(b) }
	give := func(m api.Module, p, c uint32, s string) int32 {
		m.Memory().Write(p, []byte(s)[:min(len(s), int(c))])
		return int32(len(s))
	}
	open := func() int32 { h.next++; return h.next }
	b := h.rt.NewHostModuleBuilder("ut")
	f := func(name string, fn any) { b.NewFunctionBuilder().WithFunc(fn).Export(name) }
	f("log_write", func(_ context.Context, m api.Module, p, n uint32) { h.t.Log(get(m, p, n)) })
	f("settings_get", func(_ context.Context, m api.Module, kp, kl, dp, dc uint32) int32 {
		if v, ok := h.settings[get(m, kp, kl)]; ok {
			return give(m, dp, dc, v)
		}
		return -1
	})
	f("view_query", func(_ context.Context, _ api.Module, _, _, _, _, _, _ uint32) int32 { return -1 })
	f("storage_get", func(_ context.Context, m api.Module, kp, kl, dp, dc uint32) int32 {
		if h.kvGetRC != 0 {
			return h.kvGetRC
		}
		if v, ok := h.kv[get(m, kp, kl)]; ok {
			return give(m, dp, dc, v)
		}
		return -1
	})
	f("storage_set", func(_ context.Context, m api.Module, kp, kl, vp, vl uint32) int32 {
		if h.kvFails {
			return -3
		}
		h.kv[get(m, kp, kl)] = get(m, vp, vl)
		return 0
	})
	f("http_request", func(_ context.Context, m api.Module, rp, rl, dp, dc uint32) int32 {
		var req struct {
			Method, URL string
			Headers     map[string]string
			Body        string `json:"body_b64"`
		}
		_ = json.Unmarshal([]byte(get(m, rp, rl)), &req)
		form, _ := base64.StdEncoding.DecodeString(req.Body)
		api := stripeAPI(h.stripe)
		if h.charges != nil {
			api = h.charges
		}
		out, status, ok := api.call(req.Method, strings.TrimPrefix(req.URL, "https://api.stripe.com"), string(form), req.Headers["Idempotency-Key"])
		if !ok {
			return -3
		}
		ans, _ := json.Marshal(map[string]any{"status": status, "body_b64": base64.StdEncoding.EncodeToString(out)})
		return give(m, dp, dc, string(ans))
	})
	f("blob_put_open", func(_ context.Context, m api.Module, p, n uint32) int32 {
		if h.blobs.deny {
			return -2
		}
		i := open()
		h.puts[i], h.names[i] = &bytes.Buffer{}, get(m, p, n)
		return i
	})
	f("blob_write", func(_ context.Context, m api.Module, i int32, p, n uint32) int32 {
		h.puts[i].WriteString(get(m, p, n))
		return int32(n)
	})
	f("blob_commit", func(_ context.Context, _ api.Module, i int32) int32 {
		if h.blobs.put(h.names[i], h.puts[i].Bytes()) != nil {
			return -5
		}
		return 0
	})
	f("blob_get_open", func(_ context.Context, m api.Module, p, n uint32) int32 {
		if h.blobRC != 0 {
			return h.blobRC
		}
		v, found, err := h.blobs.get(get(m, p, n))
		if err != nil {
			return -2
		}
		if !found {
			return -1
		}
		i := open()
		h.reads[i] = bytes.NewReader(v)
		return i
	})
	f("blob_read", func(_ context.Context, m api.Module, i int32, p, c uint32) int32 {
		buf := make([]byte, c)
		n, _ := h.reads[i].Read(buf)
		m.Memory().Write(p, buf[:n])
		return int32(n)
	})
	f("blob_delete", func(_ context.Context, m api.Module, p, n uint32) int32 {
		if h.blobs.del(get(m, p, n)) != nil {
			return -2
		}
		return 0
	})
	f("blob_list", func(_ context.Context, m api.Module, dp, dc uint32) int32 {
		names, err := h.blobs.list()
		if err != nil {
			return -2
		}
		ents := []map[string]any{}
		for _, n := range names {
			ents = append(ents, map[string]any{"name": n, "size": len(h.blobs.m[n])})
		}
		raw, _ := json.Marshal(ents)
		return give(m, dp, dc, string(raw))
	})
	f("payment_provider_call", func(_ context.Context, m api.Module, _, _, op, ol, _, _, dp, dc uint32) int32 {
		h.brokered++
		if get(m, op, ol) == "session_status" {
			return give(m, dp, dc, h.session)
		}
		if h.brokerRC < 0 {
			return h.brokerRC
		}
		return give(m, dp, dc, h.broker)
	})
	f("tap_to_pay_request", func(_ context.Context, m api.Module, _, _, dp, dc uint32) int32 {
		if h.tap == nil {
			return -2
		}
		return give(m, dp, dc, h.tap())
	})
	f("payment_connect", func(_ context.Context, _ api.Module, _, _, _, _, _, _, _, _ uint32) int32 { return -2 })
	f("secret_set", func(_ context.Context, _ api.Module, _, _, _, _ uint32) int32 { return -2 })
	if _, err := b.Instantiate(ctx); err != nil {
		h.t.Fatal(err)
	}
}

// refund sends one refund event and returns the exit code and decline code.
func (h *wasmHost) refund(method, id string) (exit uint32, declineCode string) {
	h.t.Helper()
	return h.send(id, "payment."+method+".refund", map[string]any{
		"amount": 500, "original_sale_id": "sale-1", "original_payments": []map[string]any{{"transaction_ref": "pi_A", "amount": 1250}}})
}

// closedEvent is a refund of 100 with a manager's decision about an older one.
func closedEvent(id, decision string) map[string]any {
	return map[string]any{"amount": 100, "original_sale_id": "sale-1", "original_payments": []map[string]any{{"transaction_ref": "pi_A", "amount": 1250}},
		"closed_refunds": []map[string]string{{"refund_id": id, "decision": decision}}}
}

// send runs the module once with one event.
func (h *wasmHost) send(id, typ string, payload map[string]any) (exit uint32, declineCode string) {
	h.t.Helper()
	in, _ := json.Marshal(map[string]any{"id": id, "type": typ, "payload": payload})
	var out bytes.Buffer
	ctx := context.Background()
	mod, err := h.rt.InstantiateModule(ctx, h.mod, wazero.NewModuleConfig().WithName("").WithStdin(bytes.NewReader(in)).
		WithStdout(&out).
		WithWalltime(func() (int64, int32) { n := h.now(); return n / 1e9, int32(n % 1e9) }, 1).
		WithNanotime(func() int64 { return h.now() }, 1).
		WithNanosleep(func(ns int64) { h.clock += ns }))
	if mod != nil {
		_ = mod.Close(ctx)
	}
	var ee *sys.ExitError
	if errors.As(err, &ee) {
		exit = ee.ExitCode()
	} else if err != nil {
		h.t.Fatal(err)
	}
	var ans struct {
		Code string `json:"decline_code"`
	}
	h.answer = out.String()
	if json.Unmarshal(out.Bytes(), &ans) != nil {
		h.t.Fatalf("answer %q", out.String())
	}
	return exit, ans.Code
}

func TestTheBuiltPluginKeepsAnUnknownRefundOpen(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the module")
	}
	h := newWasmHost(t)
	want := func(step, method, id string, exit uint32, code string) {
		t.Helper()
		if e, c := h.refund(method, id); e != exit || c != code {
			t.Errorf("%s: exit %d %q, want %d %q", step, e, c, exit, code)
		}
	}
	key := h.settings["stripe_secret_key"]

	h.stripe.script = []string{"lost"}
	want("lost answer", "stripe", "evt-1", 2, "outcome_unknown")
	delete(h.settings, "stripe_secret_key") // refused before the refund code runs
	want("then the key is gone", "stripe", "evt-1", 2, "outcome_unknown")
	want("another refund without a key", "stripe", "evt-2", 2, "no_secret_key")
	h.settings["stripe_secret_key"] = key
	want("the same refund again", "stripe", "evt-1", 0, "")
	if h.stripe.refunded["pi_A"] != 500 {
		t.Errorf("paid %d of 500", h.stripe.refunded["pi_A"])
	}

	h.stripe.script = []string{"lost"}
	want("a new refund, lost answer", "stripe", "evt-6", 2, "outcome_unknown")
	want("the till closed it and asks under a new id", "stripe", "evt-7", 2, "refund_not_sent")
	if _, c := h.send("evt-8", "payment.stripe.refund", closedEvent("evt-6", "not_refunded")); c != "refund_not_sent" {
		t.Errorf("closed as not refunded: %q", c)
	}
	if _, c := h.send("evt-9", "payment.stripe.refund", closedEvent("evt-6", "refunded")); c != "" {
		t.Errorf("closed as refunded: %q", c)
	}
	if h.stripe.refunded["pi_A"] != 1100 {
		t.Errorf("paid %d of 1100", h.stripe.refunded["pi_A"])
	}

	posts := h.stripe.posts
	h.blobs.quota = 0
	want("nothing can be written down", "stripe", "evt-3", 2, "refund_not_sent")
	want("nothing can be written down, broker", "stripe_tap", "evt-3", 2, "refund_not_sent")
	if h.stripe.posts != posts || h.brokered != 0 {
		t.Errorf("sent anyway: %d, %d", h.stripe.posts-posts, h.brokered)
	}
	h.blobs.quota = 50 << 20

	h.brokerRC = -3
	want("broker, no answer", "stripe_tap", "evt-4", 2, "outcome_unknown")
	h.brokerRC = -2
	want("broker, then denied", "stripe_tap", "evt-4", 2, "outcome_unknown")
	want("broker, another refund denied", "stripe_tap", "evt-5", 2, "refund_not_sent")
	h.brokerRC, h.broker = 0, `{"refund_id":"re_9","status":"succeeded"}`
	want("broker, the same refund again", "stripe_tap", "evt-4", 0, "")
}

// The card was declined, but the plugin's storage cannot note that the attempt
// ended. The decline is still certain: the sale must not stay locked.
func TestTheBuiltPluginPassesOnATapDeclineItCannotRecord(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the module")
	}
	h := newWasmHost(t)
	h.tap = func() string {
		h.kvFails, h.blobs.quota = true, 0
		return `{"status":"declined","decline_code":"insufficient_funds"}`
	}
	if exit, code := h.send("att-1", "payment.stripe_tap.authorize", map[string]any{"amount": 1250, "currency": "GBP"}); exit != 2 || code != "insufficient_funds" {
		t.Errorf("exit %d %q, want the card's own decline", exit, code)
	}
	if e, _ := findTapAttempt(memKV(h.kv), "att-1"); e.State != "pending" {
		t.Errorf("the end was recorded (%q), the test proves nothing", e.State)
	}
}
