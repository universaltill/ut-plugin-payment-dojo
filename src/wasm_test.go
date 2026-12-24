//go:build !wasip1

package main

// main.go exists only in the WASI build, so the other tests cannot see it. This
// runs the real module, one event per instance as the till does, against a fake
// host (names and codes: universal-till wasm_hostfns.go) and the fake Dojo.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/tetratelabs/wazero/sys"
)

type wasmHost struct {
	*rig
	t        *testing.T
	rt       wazero.Runtime
	mod      wazero.CompiledModule
	settings map[string]string
	clock    int64
	puts     map[int32]*bytes.Buffer
	names    map[int32]string
	reads    map[int32]*bytes.Reader
	next     int32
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
	h := &wasmHost{rig: newRig(t), t: t, settings: map[string]string{}, puts: map[int32]*bytes.Buffer{},
		names: map[int32]string{}, reads: map[int32]*bytes.Reader{}}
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
	b := h.rt.NewHostModuleBuilder("ut")
	f := func(name string, fn any) { b.NewFunctionBuilder().WithFunc(fn).Export(name) }
	f("log_write", func(_ context.Context, m api.Module, p, n uint32) { h.log = append(h.log, get(m, p, n)) })
	f("settings_get", func(_ context.Context, m api.Module, kp, kl, dp, dc uint32) int32 {
		if v, ok := h.settings[get(m, kp, kl)]; ok {
			return give(m, dp, dc, v)
		}
		return -1
	})
	f("storage_get", func(_ context.Context, _ api.Module, _, _, _, _ uint32) int32 { return -1 })
	f("storage_set", func(_ context.Context, _ api.Module, _, _, _, _ uint32) int32 { return 0 })
	f("payment_connect", func(_ context.Context, _ api.Module, _, _, _, _, _, _, _, _ uint32) int32 { return -2 })
	f("payment_provider_call", func(_ context.Context, m api.Module, pp, pl, op, ol, rp, rl, dp, dc uint32) int32 {
		out, rc := h.b.providerCall(get(m, pp, pl), get(m, op, ol), []byte(get(m, rp, rl)))
		if rc < 0 {
			return rc
		}
		return give(m, dp, dc, string(out))
	})
	f("blob_put_open", func(_ context.Context, m api.Module, p, n uint32) int32 {
		h.next++
		h.puts[h.next], h.names[h.next] = &bytes.Buffer{}, get(m, p, n)
		return h.next
	})
	f("blob_write", func(_ context.Context, m api.Module, i int32, p, n uint32) int32 {
		h.puts[i].WriteString(get(m, p, n))
		return int32(n)
	})
	f("blob_commit", func(_ context.Context, _ api.Module, i int32) int32 {
		if h.st.put(h.names[i], h.puts[i].Bytes()) != nil {
			return -5
		}
		return 0
	})
	f("blob_get_open", func(_ context.Context, m api.Module, p, n uint32) int32 {
		v, found, err := h.st.get(get(m, p, n))
		if err != nil {
			return -2
		}
		if !found {
			return -1
		}
		h.next++
		h.reads[h.next] = bytes.NewReader(v)
		return h.next
	})
	f("blob_read", func(_ context.Context, m api.Module, i int32, p, c uint32) int32 {
		buf := make([]byte, c)
		n, _ := h.reads[i].Read(buf)
		m.Memory().Write(p, buf[:n])
		return int32(n)
	})
	f("blob_delete", func(_ context.Context, m api.Module, p, n uint32) int32 { _ = h.st.del(get(m, p, n)); return 0 })
	f("blob_list", func(_ context.Context, m api.Module, dp, dc uint32) int32 {
		names, err := h.st.list()
		if err != nil {
			return -2
		}
		ents := []map[string]any{}
		for _, n := range names {
			ents = append(ents, map[string]any{"name": n, "size": len(h.st.m[n])})
		}
		raw, _ := json.Marshal(ents)
		return give(m, dp, dc, string(raw))
	})
	if _, err := b.Instantiate(ctx); err != nil {
		h.t.Fatal(err)
	}
}

// send runs the module once with one event.
func (h *wasmHost) send(id, hook string, payload map[string]any) (exit uint32, answer map[string]any) {
	h.t.Helper()
	in, _ := json.Marshal(map[string]any{"id": id, "type": "payment.dojo." + hook, "payload": payload})
	var out bytes.Buffer
	now := func() int64 { h.clock += 1000; return 1_800_000_000_000_000_000 + h.clock }
	ctx := context.Background()
	mod, err := h.rt.InstantiateModule(ctx, h.mod, wazero.NewModuleConfig().WithName("").WithStdin(bytes.NewReader(in)).
		WithStdout(&out).
		WithWalltime(func() (int64, int32) { n := now(); return n / 1e9, int32(n % 1e9) }, 1).
		WithNanotime(now, 1).
		WithNanosleep(func(ns int64) { h.clock += ns }))
	if mod != nil {
		_ = mod.Close(ctx)
	}
	var ee *sys.ExitError
	switch {
	case errors.As(err, &ee):
		exit = ee.ExitCode()
	case err != nil:
		h.t.Fatalf("%s: %v", hook, err)
	}
	if err := json.Unmarshal(out.Bytes(), &answer); err != nil {
		h.t.Fatalf("%s: unreadable answer %q: %v", hook, out.String(), err)
	}
	return exit, answer
}

func TestTheRealModuleAnswersEveryHook(t *testing.T) {
	h := newWasmHost(t)
	pay := map[string]any{"amount": 500, "currency": "GBP", "reader_id": refOK, "authorize_wait_seconds": 285}
	h.b.bindAuthorize(500, "GBP")

	// Nothing is sent without a record.
	h.breakStorage("refuse")
	if exit, a := h.send("e0", "authorize", pay); exit != 2 || a["decline_code"] != declineStorage || h.count("POST /terminal-sessions") != 0 {
		t.Fatalf("no storage: %d %v", exit, a)
	}
	h.fixStorage()

	exit, a := h.send("e1", "authorize", pay)
	ref, _ := a["transaction_ref"].(string)
	if exit != 0 || a["outcome"] != "approved" || ref == "" || a["receipt_text"] != nil {
		t.Fatalf("authorize: %d %v", exit, a)
	}
	if _, a := h.send("x", "status", map[string]any{"kind": "authorize", "authorize_request_id": "e1", "amount": 500, "currency": "GBP"}); a["outcome"] != "approved" {
		t.Errorf("status: %v", a)
	}
	if _, a := h.send("x", "cancel", map[string]any{"authorize_request_id": "e1"}); a["result"] != "already_ended" {
		t.Errorf("cancel: %v", a)
	}
	if _, a := h.send("x", "prompt", map[string]any{"op": "get", "authorize_request_id": "e1"}); a["prompt"] != nil {
		t.Errorf("prompt: %v", a)
	}
	if _, a := h.send("x", "receipt", map[string]any{"op": "read", "transaction_ref": ref}); a["error"] != "not_enabled" {
		t.Errorf("receipt, preview off: %v", a)
	}
	hold := map[string]any{"amount": 500, "currency": "GBP", "reader_id": refOK, "hold": true}
	if exit, a := h.send("h0", "authorize", hold); exit != 2 || a["decline_code"] != declineNoHold {
		t.Errorf("hold, preview off: %d %v", exit, a)
	}

	h.f.nextScript = []string{"Initiated", "Declined"}
	if exit, a := h.send("e2", "authorize", pay); exit != 2 || a["decline_code"] != declineCardDeclined || a["not_charged"] != true {
		t.Errorf("declined card: %d %v", exit, a)
	}
	if _, a := h.send("e3", "authorize", map[string]any{"amount": 500, "currency": "GBP"}); a["not_charged"] != nil {
		t.Errorf("no reader: %v", a)
	}

	h.b.bindRefund(500, ref)
	back := map[string]any{"amount": 200, "currency": "GBP", "original_payments": []any{map[string]any{"transaction_ref": ref, "amount": 500}}}
	for range 2 {
		if exit, a := h.send("r1", "refund", back); exit != 0 || a["outcome"] != "approved" {
			t.Fatalf("refund: %d %v", exit, a)
		}
	}
	if h.refunded(ref) != 200 {
		t.Fatalf("refunded %d", h.refunded(ref))
	}

	h.settings[previewSetting] = "true"
	if _, a := h.send("x", "receipt", map[string]any{"op": "read", "transaction_ref": ref}); a["ok"] != true {
		t.Errorf("receipt: %v", a)
	}
	h.b.bindAuthorize(500, "GBP")
	h.f.nextScript = []string{"Authorized"}
	exit, a = h.send("h1", "authorize", hold)
	held, _ := a["transaction_ref"].(string)
	if exit != 0 || a["held"] != true {
		t.Fatalf("hold: %d %v", exit, a)
	}
	take := map[string]any{"amount": 300, "held_amount": 500, "currency": "GBP", "transaction_ref": held, "authorize_request_id": "h1"}
	h.settings[previewSetting] = "false" // an open hold can still be captured
	if _, a := h.send("capture:h1:1", "capture", take); a["ok"] != true || a["captured_amount"] != 300.0 {
		t.Fatalf("capture: %v", a)
	}
	if _, a := h.send("release:h1:1", "release", take); a["ok"] != false {
		t.Errorf("release after a capture: %v", a)
	}
	if _, a := h.send("x", "readers", map[string]any{"op": "list"}); len(a["readers"].([]any)) == 0 {
		t.Errorf("readers: %v", a)
	}

	// Every hook the manifest declares is one the module knows.
	raw, _ := os.ReadFile("../manifest.json")
	var m struct {
		Hooks []struct {
			Event string `json:"event"`
		} `json:"hooks"`
	}
	_ = json.Unmarshal(raw, &m)
	var got []string
	for _, k := range m.Hooks {
		got = append(got, k.Event)
	}
	for _, k := range []string{"authorize", "requested", "refund", "readers", "cancel", "status", "prompt", "receipt", "capture", "release"} {
		if !slices.Contains(got, "payment.dojo."+k) {
			t.Errorf("the manifest does not declare %s", k)
		}
	}
}
