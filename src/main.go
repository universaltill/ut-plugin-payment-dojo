//go:build wasip1

// Dojo card terminal (Pay at Counter through core's payment broker, ADR-0265) - a WASI
// command the till runs per payment.dojo.* event. authorize is BLOCKING (exit
// 0 = approved, 2 = declined, basket kept). The plugin holds no Dojo
// key, has no settings and makes no HTTP call of its own: every call is
// payment_provider_call("dojo", op). No card data reaches it (ADR-0127).
package main

import (
	"encoding/json"
	"io"
	"os"
	"runtime"
	"strings"
	"time"
	"unsafe"
)

//go:wasmimport ut log_write
func logWrite(ptr, n uint32)

//go:wasmimport ut storage_set
func storageSet(kPtr, kLen, vPtr, vLen uint32) int32

//go:wasmimport ut storage_get
func storageGet(kPtr, kLen, dstPtr, dstCap uint32) int32

//go:wasmimport ut payment_provider_call
func paymentProviderCall(pPtr, pLen, oPtr, oLen, rPtr, rLen, dstPtr, dstCap uint32) int32

func ptrOf(b []byte) (uint32, uint32) {
	if len(b) == 0 {
		return 0, 0
	}
	return uint32(uintptr(unsafe.Pointer(&b[0]))), uint32(len(b))
}

func init() {
	logHook = func(m string) {
		p, n := ptrOf([]byte(m))
		logWrite(p, n)
	}
}

type hostStorage struct{}

func (hostStorage) put(key string, v []byte) error {
	kp, kl := ptrOf([]byte(key))
	vp, vl := ptrOf(v)
	if rc := storageSet(kp, kl, vp, vl); rc != 0 {
		return os.ErrInvalid
	}
	return nil
}

func (hostStorage) get(key string) string {
	kp, kl := ptrOf([]byte(key))
	v, _ := readGrow(func(dst []byte) int32 {
		dp, dc := ptrOf(dst)
		return storageGet(kp, kl, dp, dc)
	})
	return v
}

const brokerBuf = 64 * 1024

type hostBroker struct{}

// providerCall never re-calls on a short buffer: a repeat could start a second
// payment. An answer longer than the buffer is a host error (-3).
func (hostBroker) providerCall(provider, op string, body []byte) ([]byte, int32) {
	prov, o := []byte(provider), []byte(op)
	pp, pl := ptrOf(prov)
	op2, ol := ptrOf(o)
	rp, rl := ptrOf(body)
	buf := make([]byte, brokerBuf)
	bp, bc := ptrOf(buf)
	n := paymentProviderCall(pp, pl, op2, ol, rp, rl, bp, bc)
	runtime.KeepAlive(prov)
	runtime.KeepAlive(o)
	runtime.KeepAlive(body)
	if n < 0 {
		return nil, n
	}
	if int(n) > len(buf) {
		return nil, -3
	}
	return buf[:n], n
}

type realClock struct{}

func (realClock) now() time.Time        { return time.Now() }
func (realClock) sleep(d time.Duration) { time.Sleep(d) }

func answer(fields map[string]any, code int) {
	b, _ := json.Marshal(fields)
	_, _ = os.Stdout.Write(append(b, '\n'))
	os.Exit(code)
}

func approve(amount int64, currency, ref, auth string, tip int64) {
	f := map[string]any{"provider": "dojo", "amount": amount, "currency": currency,
		"outcome": "approved", "transaction_ref": ref}
	if auth != "" {
		f["auth_code"] = auth
	}
	if tip > 0 {
		f["tip_amount"] = tip
	}
	logf("dojo: APPROVED %d %s (%s)", amount, currency, maskRef(ref))
	answer(f, 0)
}

func decline(amount int64, currency, reason string) {
	logf("dojo: DECLINED %d %s (%s)", amount, currency, reason)
	answer(map[string]any{"provider": "dojo", "amount": amount, "currency": currency,
		"outcome": "declined", "decline_code": reason}, 2)
}

func main() {
	start := time.Now()
	raw, _ := io.ReadAll(os.Stdin)
	ev := parseEvent(raw)
	p := ev.Payload
	b := hostBroker{}
	if strings.HasPrefix(ev.Type, "ui.") { // the connection card (slot payments.providers)
		uiMain(raw)
	}
	switch {
	case strings.HasSuffix(ev.Type, ".requested"):
		os.Exit(0) // post-sale notice: core already holds transaction_ref
	case strings.HasSuffix(ev.Type, ".readers"):
		_, _ = os.Stdout.Write(append(readersAnswer(b, p), '\n'))
		os.Exit(0)
	case strings.HasSuffix(ev.Type, ".refund"):
		ref, reason := refundMain(b, realClock{}, hostStorage{}, ev)
		if reason != "" {
			decline(p.Amount, p.Currency, reason)
		}
		approve(p.Amount, p.Currency, ref, "", 0)
	case strings.HasSuffix(ev.Type, ".authorize"):
		c := &charger{b: b, clk: realClock{}, kv: hostStorage{}, start: start,
			req: request{Event: ev.ID, Reader: p.ReaderID, Amount: p.Amount, Currency: p.Currency}}
		if out := c.run(); out.approved {
			approve(p.Amount, p.Currency, out.ref, out.auth, out.tip)
		} else {
			decline(p.Amount, p.Currency, out.reason)
		}
	}
	decline(p.Amount, p.Currency, "unsupported_event")
}
