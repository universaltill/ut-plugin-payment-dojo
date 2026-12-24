//go:build wasip1

// Dojo card terminal (Pay at Counter through core's payment broker, ADR-0265) - a WASI
// command the till runs per payment.dojo.* event. authorize is BLOCKING (exit
// 0 = approved, 2 = declined, basket kept). The plugin holds no Dojo
// key and makes no HTTP call of its own: every call is
// payment_provider_call("dojo", op). No card data reaches it (ADR-0127).
package main

import (
	"encoding/json"
	"fmt"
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

//go:wasmimport ut settings_get
func settingsGet(kPtr, kLen, dstPtr, dstCap uint32) int32

//go:wasmimport ut blob_put_open
func blobPutOpen(nPtr, nLen uint32) int32

//go:wasmimport ut blob_write
func blobWrite(h int32, ptr, n uint32) int32

//go:wasmimport ut blob_commit
func blobCommit(h int32) int32

//go:wasmimport ut blob_get_open
func blobGetOpen(nPtr, nLen uint32) int32

//go:wasmimport ut blob_read
func blobRead(h int32, dstPtr, dstCap uint32) int32

//go:wasmimport ut blob_delete
func blobDelete(nPtr, nLen uint32) int32

//go:wasmimport ut blob_list
func blobList(dstPtr, dstCap uint32) int32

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

func setting(key string) string {
	kp, kl := ptrOf([]byte(key))
	v, _ := readGrow(func(dst []byte) int32 {
		dp, dc := ptrOf(dst)
		return settingsGet(kp, kl, dp, dc)
	})
	return v
}

// hostBlobs is blob:own (ADR-0121). Codes: -1 no such blob, -2 permission not
// granted, -4 bad name, -5 quota.
type hostBlobs struct{}

const maxBlobRead = 1 << 20

// del removes a blob; one that is not there is no error.
func (hostBlobs) del(name string) error {
	np, nl := ptrOf([]byte(name))
	if rc := blobDelete(np, nl); rc != 0 && rc != -1 {
		return fmt.Errorf("blob_delete %q: host code %d", name, rc)
	}
	return nil
}

// list returns the names of all blobs of this plugin.
func (hostBlobs) list() ([]string, error) {
	var raw string
	var n int32
	for range 3 { // another event may add a file between the two calls
		raw, n = readGrow(func(dst []byte) int32 {
			p, c := ptrOf(dst)
			return blobList(p, c)
		})
		if n >= 0 {
			break
		}
	}
	if n < 0 {
		return nil, fmt.Errorf("blob_list: host code %d", n)
	}
	return blobNames([]byte(raw))
}

func (hostBlobs) put(name string, b []byte) error {
	np, nl := ptrOf([]byte(name))
	h := blobPutOpen(np, nl)
	if h < 0 {
		return fmt.Errorf("blob_put_open %q: host code %d", name, h)
	}
	if len(b) > 0 {
		bp, bl := ptrOf(b)
		if n := blobWrite(h, bp, bl); n != int32(len(b)) {
			return fmt.Errorf("blob_write %q: host code %d", name, n)
		}
	}
	if rc := blobCommit(h); rc != 0 {
		return fmt.Errorf("blob_commit %q: host code %d", name, rc)
	}
	return nil
}

func (hostBlobs) get(name string) ([]byte, bool, error) {
	np, nl := ptrOf([]byte(name))
	h := blobGetOpen(np, nl)
	if h == -1 {
		return nil, false, nil
	}
	if h < 0 {
		return nil, false, fmt.Errorf("blob_get_open %q: host code %d", name, h)
	}
	var out []byte
	buf := make([]byte, 16<<10)
	for {
		bp, bc := ptrOf(buf)
		n := blobRead(h, bp, bc)
		if n < 0 {
			return nil, false, fmt.Errorf("blob_read %q: host code %d", name, n)
		}
		if n == 0 {
			return out, true, nil // the host releases the handle at the end
		}
		out = append(out, buf[:n]...)
		if len(out) > maxBlobRead {
			return nil, false, fmt.Errorf("blob %q larger than %d bytes", name, maxBlobRead)
		}
	}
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

func approve(amount int64, currency string, o outcome) {
	f := map[string]any{"provider": "dojo", "amount": amount, "currency": currency,
		"outcome": "approved", "transaction_ref": o.ref}
	if o.auth != "" {
		f["auth_code"] = o.auth
	}
	if o.tip > 0 {
		f["tip_amount"] = o.tip
	}
	if o.receipt != "" {
		f["receipt_text"] = o.receipt
	}
	if o.held {
		f["held"] = true
		if o.expires != "" {
			f["expires_at"] = o.expires
		}
	}
	logOutcome(o, amount, currency)
	answer(f, 0)
}

// say prints the answer of a hook that never declines anything.
func say(b []byte) {
	_, _ = os.Stdout.Write(append(b, '\n'))
	os.Exit(0)
}

func decline(amount int64, currency string, o outcome) {
	logOutcome(o, amount, currency)
	f := map[string]any{"provider": "dojo", "amount": amount, "currency": currency,
		"outcome": "declined", "decline_code": o.reason}
	if o.notCharged {
		f["not_charged"] = true // contract: only beside a decline that Dojo has confirmed
	}
	answer(f, 2)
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
	clk, st := realClock{}, hostBlobs{}
	opts := optionsFrom(setting)
	switch {
	case strings.HasSuffix(ev.Type, ".requested"):
		os.Exit(0) // post-sale notice: core already holds transaction_ref
	case strings.HasSuffix(ev.Type, ".readers"):
		say(readersAnswer(b, opts.manualTID, p))
	case strings.HasSuffix(ev.Type, ".status"):
		say(statusAnswer(b, clk, st, p))
	case strings.HasSuffix(ev.Type, ".cancel"):
		say(cancelAnswer(b, clk, st, p))
	case strings.HasSuffix(ev.Type, ".prompt"):
		say(promptAnswer(b, clk, st, opts.signature, p))
	case strings.HasSuffix(ev.Type, ".receipt"):
		say(receiptAnswer(b, opts.receipts, p))
	case strings.HasSuffix(ev.Type, ".capture"):
		say(captureAnswer(b, clk, st, ev))
	case strings.HasSuffix(ev.Type, ".release"):
		say(releaseAnswer(b, clk, st, ev))
	case strings.HasSuffix(ev.Type, ".refund"):
		ref, reason := refundMain(b, clk, st, ev)
		if reason != "" {
			decline(p.Amount, p.Currency, refused(reason))
		}
		approve(p.Amount, p.Currency, outcome{approved: true, ref: ref})
	case strings.HasSuffix(ev.Type, ".authorize"):
		c := &charger{b: b, clk: clk, st: st, opts: opts, start: start,
			req: request{Event: ev.ID, Reader: p.ReaderID, Amount: p.Amount, Currency: p.Currency, Wait: p.Wait, Hold: p.Hold}}
		if out := c.run(); out.approved {
			approve(p.Amount, p.Currency, out)
		} else {
			decline(p.Amount, p.Currency, out)
		}
	}
	decline(p.Amount, p.Currency, refused("unsupported_event"))
}
