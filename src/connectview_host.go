//go:build wasip1

package main

// Host seam of the connection card: payment_connect (core's broker; ops status
// and disconnect). Same buffer ABI as payment_provider_call: min(len, cap)
// bytes written, the full length returned, negative = host code.

import (
	"os"
	"runtime"
	"time"
)

//go:wasmimport ut payment_connect
func paymentConnect(pPtr, pLen, oPtr, oLen, rPtr, rLen, dstPtr, dstCap uint32) int32

type hostConnect struct{}

func (hostConnect) connect(provider, op string, req []byte) ([]byte, int32) {
	prov, o := []byte(provider), []byte(op)
	pp, pl := ptrOf(prov)
	op2, ol := ptrOf(o)
	rp, rl := ptrOf(req)
	buf := make([]byte, brokerBuf)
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

// uiMain answers a ui.view.ask / ui.action.ask event on stdout and exits.
func uiMain(raw []byte) {
	c := &connCtx{host: hostConnect{}, kv: hostStorage{}, now: time.Now}
	_, _ = os.Stdout.Write(append(c.answer(parseUIEvent(raw)), '\n'))
	os.Exit(0)
}
