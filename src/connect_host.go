//go:build wasip1

package main

// Host seam of the Connect Stripe panel: payment_connect (core's broker, the
// ops start/status/confirm/cancel/disconnect) and secret_set. Same buffer ABI
// as payment_provider_call: min(len, cap) bytes written, the full length
// returned, negative = host code.

import (
	"io"
	"os"
	"runtime"
	"time"
)

//go:wasmimport ut payment_connect
func paymentConnect(pPtr, pLen, oPtr, oLen, rPtr, rLen, dstPtr, dstCap uint32) int32

//go:wasmimport ut secret_set
func secretSet(kPtr, kLen, vPtr, vLen uint32) int32

type hostConnect struct{}

func (hostConnect) connect(provider, op string, req []byte) ([]byte, int32) {
	prov, o := []byte(provider), []byte(op)
	pp, pl := ptrOf(prov)
	op2, ol := ptrOf(o)
	rp, rl := ptrOf(req)
	buf := make([]byte, tapBufSize)
	bp, bc := ptrOf(buf)
	n := paymentConnect(pp, pl, op2, ol, rp, rl, bp, bc)
	runtime.KeepAlive(prov)
	runtime.KeepAlive(o)
	runtime.KeepAlive(req)
	if n < 0 {
		return nil, n
	}
	if int(n) > len(buf) {
		return nil, -3
	}
	return buf[:n], n
}

func (hostConnect) secretSetKey(key, value string) int32 {
	kb, vb := []byte(key), []byte(value)
	kp, kl := ptrOf(kb)
	vp, vl := ptrOf(vb)
	rc := secretSet(kp, kl, vp, vl)
	runtime.KeepAlive(kb)
	runtime.KeepAlive(vb)
	return rc
}

func (hostConnect) hasOwnKey() bool { return setting(secretKeySetting) != "" }

// uiMain answers a ui.view.ask / ui.action.ask event on stdout and exits.
func uiMain(raw []byte) {
	_ = io.Discard
	c := &connectCtx{host: hostConnect{}, kv: pluginKV, now: time.Now, enabled: connectEnabled(setting)}
	out := c.answer(parseUIEvent(raw))
	_, _ = os.Stdout.Write(append(out, '\n'))
	os.Exit(0)
}
