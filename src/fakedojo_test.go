package main

// A fake Dojo server (loopback httptest, no real network) that follows the
// DOCUMENTED API: https://docs.dojo.tech/api/v3/bundled.json (version
// 2026-02-27) and the Pay at Counter pages (terminal list, payment intents,
// terminal sessions, matched refunds by intent). It is NOT a recording of
// Dojo and it has never met a real Dojo terminal: every word the plugin relies
// on that the docs do not spell out is marked [U] in CLAUDE.md.
//
// fakeBroker plays core + the ut-cloud relay (ADR-0265 s1): it reads the REAL
// manifest.json connect.relay block and checks each op the way the cloud
// engine does (allow-list, path params, query names, body cap, idempotency
// header, amount binding, refund reference), adds the shop's key and Dojo's
// fixed headers, sends it to the fake and answers {status, body}. So a test
// passing here proves the plugin's requests match its own descriptor.
//
// All ids and keys are made up.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	keyTest  = "sk_sandbox_MADEUPKEY000000000000000000"
	termOK   = "tm_sandbox_0000000000000000000000a1"
	refOK    = "ds_0000000000000000000000a1"
	termDec  = "tm_sandbox_0000000000000000000000a2"
	refDec   = "ds_0000000000000000000000a2"
	termExp  = "tm_sandbox_0000000000000000000000a3"
	refExp   = "ds_0000000000000000000000a3"
	termSig  = "tm_sandbox_0000000000000000000000a4"
	refSig   = "ds_0000000000000000000000a4"
	termHang = "tm_sandbox_0000000000000000000000a5"
	refHang  = "ds_0000000000000000000000a5"
	termBusy = "tm_sandbox_0000000000000000000000a6"
	refBusy  = "ds_0000000000000000000000a6"
	termOff  = "tm_sandbox_0000000000000000000000a7"
	refOff   = "ds_0000000000000000000000a7"
	refGone  = "ds_0000000000000000000000ff" // a machine the shop does not have
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time        { return c.t }
func (c *fakeClock) sleep(d time.Duration) { c.t = c.t.Add(d) }

type memKV struct {
	m      map[string]string
	refuse bool
}

func newKV() *memKV                    { return &memKV{m: map[string]string{}} }
func (k *memKV) get(key string) string { return k.m[key] }
func (k *memKV) put(key string, v []byte) error {
	if k.refuse {
		return fmt.Errorf("refused")
	}
	k.m[key] = string(v)
	return nil
}

// memBlobs is blob:own in memory.
type memBlobs struct {
	m    map[string][]byte
	mode string // "" | refuse (a write fails) | drop (a write is acknowledged and lost) | read (reads fail)
	// refusePut fails single writes: the store breaks at one point only.
	refusePut func(name, data string) bool
}

func (b *memBlobs) get(n string) ([]byte, bool, error) {
	if b.mode == "read" {
		return nil, false, fmt.Errorf("read failed")
	}
	v, ok := b.m[n]
	return v, ok, nil
}

func (b *memBlobs) put(n string, v []byte) error {
	if !blobNameRe.MatchString(n) {
		return fmt.Errorf("bad name %q", n)
	}
	if b.refusePut != nil && b.refusePut(n, string(v)) {
		return fmt.Errorf("refused")
	}
	switch b.mode {
	case "refuse":
		return fmt.Errorf("refused")
	case "drop":
		return nil
	}
	b.m[n] = append([]byte{}, v...)
	return nil
}

func (b *memBlobs) del(n string) error { delete(b.m, n); return nil }

func (b *memBlobs) list() ([]string, error) {
	if b.mode == "read" {
		return nil, fmt.Errorf("list failed")
	}
	return slices.Sorted(maps.Keys(b.m)), nil
}

var blobNameRe = regexp.MustCompile(`^[a-z0-9._-]{1,128}$`)

type fIntent struct {
	ID, Status, Cur, Ref, Auth string
	Amount, Tips, Refunded     int64
	Sessions                   []string
	Manual                     bool
	Captures                   []fCapture
	Config                     map[string]any
	Expire                     string
}

type fCapture struct {
	Amount int64
	Status string
}

type fSession struct {
	ID, Intent, Term string
	Script           []string
	I                int
	Status           string
	Presented        bool
	Refund           int64  // a refund session: what goes back
	Matched          string // ... on this payment
}

type fakeDojo struct {
	t            *testing.T
	srv          *httptest.Server
	mu           sync.Mutex
	intents      map[string]*fIntent
	sessions     map[string]*fSession
	order        []string // session ids, creation order
	byKey        map[string]string
	refunds      map[string]string
	next         int
	sameTID      bool
	cardRefunds  int64 // paid back by refund sessions
	tip          int64
	reqs         []string // "METHOD path" only, never a body or a header
	noIdemp      bool     // the intent create ignores idempotencyKey (the docs name it only for refunds)
	nullRefunded bool     // refundedAmount is null, as the schema allows
	denyAll      int      // when set, every call answers this status (401: a bad key)
	short        int64    // the captured amount is this much below the intent (a short capture)
	termStat     map[string]string
	// nextScript, when set, is the script of the next session created (then cleared).
	nextScript   []string
	slip         []any // the receipt lines of a captured session
	captureCode  int   // when set, a capture is answered with it and nothing moves
	reverseCode  int
	refundStatus int // when set, every refund request is answered with it and nothing moves
	// newestFirst lists terminalSessionHistory newest first: the order is not documented [U].
	newestFirst bool
	// hideLive leaves sessions that still run out of terminalSessionHistory:
	// Dojo calls it "the past events of the terminal session".
	hideLive bool
}

func newFake(t *testing.T) *fakeDojo {
	f := &fakeDojo{t: t, intents: map[string]*fIntent{}, sessions: map[string]*fSession{},
		byKey: map[string]string{}, refunds: map[string]string{},
		termStat: map[string]string{termOK: "Available", termDec: "Available", termExp: "Available",
			termSig: "Available", termHang: "InUse", termBusy: "Available", termOff: "Offline"}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

var scripts = map[string][]string{
	termOK:   {"Initiated", "Initiated", "Captured"},
	termDec:  {"Initiated", "Declined"},
	termExp:  {"Initiated", "Expired"},
	termSig:  {"Initiated", "SignatureVerificationRequired"},
	termHang: {"Initiated"},
	termBusy: {"Initiated"},
	termOff:  {"Initiated"},
}

// tidOf is a made-up 8-character TID, a different one per machine.
func tidOf(term string) string { return "990000" + term[len(term)-2:] }

func (f *fakeDojo) tid(term string) string {
	if f.sameTID {
		return tidOf(termOK)
	}
	return tidOf(term)
}

func (f *fakeDojo) id(prefix string) string {
	f.next++
	return fmt.Sprintf("%s_sandbox_%024x", prefix, f.next)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func problem(w http.ResponseWriter, code int, title string) {
	writeJSON(w, code, map[string]any{"type": "https://tools.ietf.org/html/rfc7231", "title": title, "status": code, "traceId": "00-test"})
}

func money(v int64, cur string) map[string]any {
	return map[string]any{"value": v, "currencyCode": cur}
}

func (f *fakeDojo) intentJSON(in *fIntent) map[string]any {
	hist := []any{}
	for _, sid := range in.Sessions {
		s := f.sessions[sid]
		if f.hideLive && (s.Status == "InitiateRequested" || s.Status == "Initiated" || s.Status == "SignatureVerificationRequired") {
			continue
		}
		h := map[string]any{"terminalSession": map[string]any{"id": s.ID, "status": s.Status, "terminalId": s.Term}}
		if f.newestFirst {
			hist = append([]any{h}, hist...)
		} else {
			hist = append(hist, h)
		}
	}
	out := map[string]any{"id": in.ID, "status": in.Status, "captureMode": map[bool]string{true: "Manual", false: "Auto"}[in.Manual], "reference": in.Ref,
		"amount": money(in.Amount, in.Cur), "tipsAmount": money(in.Tips, in.Cur),
		"totalAmount": money(in.Amount+in.Tips, in.Cur), "refundedAmount": f.refundedShown(in), "captures": capturesJSON(in),
		"terminalSessionHistory": hist}
	if in.Status == "Captured" || in.Status == "Refunded" || in.Status == "Authorized" {
		out["paymentDetails"] = map[string]any{"authCode": in.Auth, "card": map[string]any{"cardType": "VISA", "last4PAN": "4242",
			"cardNumber": "4242 42** **** 4242", "cardName": "MADE UP", "expiryDate": "12/30", "entryMode": "Contactless", "verificationMethod": "None"}}
	}
	return out
}

func capturesJSON(in *fIntent) []any {
	out := []any{}
	for i, c := range in.Captures {
		out = append(out, map[string]any{"id": fmt.Sprintf("cp_%d", i), "amount": c.Amount, "status": c.Status})
	}
	return out
}

func (f *fakeDojo) sessionJSON(s *fSession) map[string]any {
	out := map[string]any{"id": s.ID, "terminalId": s.Term, "status": s.Status,
		"notificationEvents": []any{map[string]any{"notificationType": "PresentCard"}},
		"statusEvents":       []any{}, "details": map[string]any{"sessionType": "Sale", "sale": map[string]any{"paymentIntentId": s.Intent}}}
	if f.slip != nil && s.Status == "Captured" {
		out["receipt"] = map[string]any{"lines": f.slip}
	}
	return out
}

func (f *fakeDojo) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, r.Method+" "+r.URL.Path)
	if f.denyAll != 0 {
		problem(w, f.denyAll, "denied")
		return
	}
	if r.Header.Get("Authorization") != "Basic "+keyTest {
		problem(w, 401, "Unauthorized")
		return
	}
	if r.Header.Get("version") != "2026-02-27" {
		problem(w, 400, "version header required")
		return
	}
	isTerm := strings.HasPrefix(r.URL.Path, "/terminal")
	if isTerm && (r.Header.Get("software-house-id") == "" || r.Header.Get("reseller-id") == "") {
		problem(w, 400, "software-house-id required")
		return
	}
	var body map[string]any
	if r.Body != nil {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.Method == "GET" && r.URL.Path == "/terminals":
		rows := []any{}
		for _, id := range []string{termOK, termDec, termExp, termSig, termHang, termBusy, termOff} {
			if st := r.URL.Query().Get("statuses"); st != "" && st != f.termStat[id] {
				continue
			}
			rows = append(rows, map[string]any{"id": id, "status": f.termStat[id],
				"properties": map[string]any{"tid": f.tid(id)}, "updatedAt": "2026-12-17T10:00:00Z"})
		}
		writeJSON(w, 200, rows)
	case r.Method == "POST" && r.URL.Path == "/payment-intents":
		key := r.Header.Get("idempotencyKey")
		if key != "" && !f.noIdemp && f.byKey[key] != "" {
			writeJSON(w, 200, f.intentJSON(f.intents[f.byKey[key]]))
			return
		}
		am, _ := body["amount"].(map[string]any)
		v, _ := am["value"].(float64)
		cur, _ := am["currencyCode"].(string)
		ref, _ := body["reference"].(string)
		if v <= 0 || (cur != "GBP" && cur != "EUR") || ref == "" || (body["captureMode"] != "Auto" && !(body["captureMode"] == "Manual" && body["autoExpireAction"] == "Release" && body["autoExpireIn"] != nil)) {
			problem(w, 400, "One or more validation errors occurred.")
			return
		}
		in := &fIntent{ID: f.id("pi"), Status: "Created", Cur: cur, Ref: ref, Amount: int64(v), Manual: body["captureMode"] == "Manual"}
		in.Config, _ = body["config"].(map[string]any)
		f.intents[in.ID] = in
		if key != "" {
			f.byKey[key] = in.ID
		}
		writeJSON(w, 200, f.intentJSON(in))
	case len(parts) == 2 && parts[0] == "payment-intents" && r.Method == "GET":
		in := f.intents[parts[1]]
		if in == nil || in.Status == "Canceled" && r.URL.Query().Get("returnCanceled") != "true" {
			problem(w, 404, "not found") // documented: a cancelled intent needs returnCanceled=true
			return
		}
		writeJSON(w, 200, f.intentJSON(in))
	case len(parts) == 2 && parts[0] == "payment-intents" && r.Method == "DELETE":
		in := f.intents[parts[1]]
		if in == nil || in.Status != "Created" {
			problem(w, 400, "cannot cancel")
			return
		}
		in.Status = "Canceled"
		writeJSON(w, 200, f.intentJSON(in))
	case r.Method == "POST" && r.URL.Path == "/terminal-sessions":
		term, _ := body["terminalId"].(string)
		det, _ := body["details"].(map[string]any)
		sale, _ := det["sale"].(map[string]any)
		if kind, _ := det["sessionType"].(string); kind == "MatchedRefund" {
			f.refundSession(w, term, det)
			return
		}
		pid, _ := sale["paymentIntentId"].(string)
		in := f.intents[pid]
		sc, known := scripts[term]
		switch {
		case !known || term == termOff:
			problem(w, 404, "terminal unavailable")
		case term == termBusy:
			problem(w, 409, "terminal busy")
		case det["sessionType"] != "Sale" || in == nil || in.Status != "Created":
			problem(w, 400, "bad request")
		default:
			for _, sid := range in.Sessions {
				if s := f.sessions[sid]; s.Status == "InitiateRequested" || s.Status == "Initiated" || s.Status == "SignatureVerificationRequired" {
					problem(w, 409, "an active session exists")
					return
				}
			}
			if f.nextScript != nil {
				sc, f.nextScript = f.nextScript, nil
			}
			s := &fSession{ID: f.id("ts"), Intent: pid, Term: term, Script: sc, Status: "InitiateRequested"}
			f.sessions[s.ID] = s
			f.order = append(f.order, s.ID)
			in.Sessions = append(in.Sessions, s.ID)
			writeJSON(w, 200, f.sessionJSON(s))
		}
	case len(parts) >= 2 && parts[0] == "terminal-sessions":
		s := f.sessions[parts[1]]
		if s == nil {
			problem(w, 404, "not found")
			return
		}
		switch {
		case r.Method == "GET" && len(parts) == 2:
			f.advance(s)
			writeJSON(w, 200, f.sessionJSON(s))
		case r.Method == "PUT" && len(parts) == 3 && parts[2] == "cancel":
			if s.Status == "Initiated" && !s.Presented || s.Status == "InitiateRequested" {
				s.Status = "Canceled"
				writeJSON(w, 200, f.sessionJSON(s))
				return
			}
			problem(w, 422, "cannot cancel")
		case r.Method == "PUT" && len(parts) == 3 && parts[2] == "signature":
			yes, isBool := body["accepted"].(bool)
			switch {
			case !isBool:
				problem(w, 400, "accepted is required")
				return
			case s.Status != "SignatureVerificationRequired":
				problem(w, 422, "no signature verification required")
				return
			case yes:
				s.Status, s.Script, s.I = "SignatureVerificationAccepted", []string{"SignatureVerificationAccepted", "Captured"}, 0
			default:
				s.Status, s.Script, s.I = "SignatureVerificationRejected", nil, 0
			}
			writeJSON(w, 200, f.sessionJSON(s))
		default:
			problem(w, 404, "not found")
		}
	case len(parts) == 3 && parts[0] == "payment-intents" && parts[2] == "refunds" && r.Method == "POST":
		key := r.Header.Get("idempotencyKey")
		in := f.intents[parts[1]]
		am, _ := body["amount"].(float64)
		if f.refundStatus != 0 {
			problem(w, f.refundStatus, "refund answer")
			return
		}
		if key == "" || in == nil {
			problem(w, 400, "bad request")
			return
		}
		if rid := f.refunds[parts[1]+key]; rid != "" {
			writeJSON(w, 200, map[string]any{"paymentIntentId": in.ID, "refundId": rid})
			return
		}
		if in.Status != "Captured" || am < 1 || int64(am) > in.Amount+in.Tips-in.Refunded {
			problem(w, 400, "refund not allowed")
			return
		}
		in.Refunded += int64(am)
		if in.Refunded == in.Amount+in.Tips {
			in.Status = "Refunded"
		}
		rid := f.id("re")
		f.refunds[parts[1]+key] = rid
		writeJSON(w, 200, map[string]any{"paymentIntentId": in.ID, "refundId": rid})
	case len(parts) == 3 && parts[0] == "payment-intents" && r.Method == "POST":
		in := f.intents[parts[1]]
		held := in != nil && in.Manual && in.Status == "Authorized"
		switch parts[2] {
		case "captures":
			am, _ := body["amount"].(float64)
			if f.captureCode != 0 {
				problem(w, f.captureCode, "capture answer")
			} else if !held || am < 1 || int64(am) > in.Amount {
				problem(w, 409, "cannot capture")
			} else {
				in.Status, in.Captures = "Captured", append(in.Captures, fCapture{int64(am), "Successful"})
				writeJSON(w, 200, map[string]any{"captureId": f.id("cp"), "message": "ok"})
			}
		case "reversal":
			if f.reverseCode != 0 {
				problem(w, f.reverseCode, "reversal answer")
			} else if !held {
				problem(w, 409, "cannot reverse")
			} else {
				in.Status = "Reversed"
				writeJSON(w, 200, map[string]any{"reversalId": f.id("rv")})
			}
		case "amount":
			m, _ := body["amount"].(map[string]any)
			v, _ := m["value"].(float64)
			if !held || int64(v) < in.Amount {
				problem(w, 400, "cannot change")
				return
			}
			in.Amount = int64(v) // the documented field is the new total
			writeJSON(w, 200, f.intentJSON(in))
		default:
			problem(w, 404, "no such route")
		}
	default:
		problem(w, 404, "no such route")
	}
}

// refundSession: a refund on the card machine. The end of its script "Captured"
// is Dojo's word for a refund that went through.
func (f *fakeDojo) refundSession(w http.ResponseWriter, term string, det map[string]any) {
	sc, known := scripts[term]
	if f.nextScript != nil {
		sc, f.nextScript = f.nextScript, nil
	}
	m, _ := det["matchedRefund"].(map[string]any)
	am, _ := m["amount"].(map[string]any)
	v, _ := am["value"].(float64)
	pid, _ := m["paymentIntentId"].(string)
	in := f.intents[pid]
	if !known || v < 1 || in == nil || int64(v) > in.Amount+in.Tips-in.Refunded {
		problem(w, 400, "bad refund session")
		return
	}
	s := &fSession{ID: f.id("ts"), Term: term, Script: sc, Status: "InitiateRequested", Refund: int64(v), Matched: pid}
	f.sessions[s.ID] = s
	f.order = append(f.order, s.ID)
	writeJSON(w, 200, f.sessionJSON(s))
}

func (f *fakeDojo) advance(s *fSession) {
	if s.I < len(s.Script) {
		s.Status = s.Script[s.I]
		s.I++
	}
	if s.Status == "Initiated" && s.I >= 2 {
		s.Presented = true
	}
	if s.Refund > 0 {
		if s.Status == "Captured" {
			if in := f.intents[s.Matched]; in != nil {
				in.Refunded += s.Refund
			}
			f.cardRefunds += s.Refund
			s.Refund = 0
			s.Script = nil
		}
		return
	}
	if in := f.intents[s.Intent]; in != nil && in.Manual && s.Status == "Authorized" && in.Status == "Created" {
		in.Status, in.Auth = "Authorized", "AUTH01"
	}
	if s.Status == "Captured" {
		if in := f.intents[s.Intent]; in.Status == "Created" {
			in.Status, in.Auth, in.Tips = "Captured", "AUTH01", f.tip
			in.Amount -= f.short
		}
	}
	if s.Status == "Declined" || s.Status == "Expired" || s.Status == "Canceled" {
		return
	}
}

// ---- the broker ----

type relayOpSpec struct {
	Method      string            `json:"method"`
	Path        string            `json:"path"`
	Query       []string          `json:"query"`
	BodyMax     int               `json:"body_max"`
	Idempotency string            `json:"idempotency_header"`
	Binding     string            `json:"binding"`
	Amount      string            `json:"amount"`
	Currency    string            `json:"currency"`
	Roles       []string          `json:"roles"`
	BodyFields  []string          `json:"body_fields"`
	BodyConst   map[string]string `json:"body_const"`
}

type manifestFile struct {
	Connect struct {
		Headers map[string]string      `json:"headers"`
		Relay   map[string]relayOpSpec `json:"relay"`
	} `json:"connect"`
}

func loadManifest(t *testing.T) manifestFile {
	t.Helper()
	raw, err := os.ReadFile("../manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var m manifestFile
	if err := json.Unmarshal(raw, &m); err != nil || len(m.Connect.Relay) == 0 {
		t.Fatalf("manifest connect.relay: %v", err)
	}
	return m
}

type fakeBroker struct {
	f       *fakeDojo
	m       manifestFile
	down    bool
	connect bool
	lose    string // relay op whose reply is lost once AFTER the request reached Dojo
	loseN   int
	drop    map[string]int // relay op -> how many calls are lost BEFORE they reach Dojo
	bind    *struct {
		amount, maxRefund  int64
		currency, refundPI string
	}
	after func(op string) // runs when Dojo has answered
	hook  func(op string) // runs before a call reaches Dojo: another plugin call at the same moment
	log   []string
	keys  []string
	sent  []string
}

func newBroker(f *fakeDojo, m manifestFile) *fakeBroker {
	return &fakeBroker{f: f, m: m, connect: true}
}

var noKeepAlive = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}

var (
	relayValRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	paramRe    = regexp.MustCompile(`\{param:([a-z_]+)\}`)
)

// allowUndeclared adds the relay ops a till seam would need (they are listed in
// docs/capability-matrix.md and are NOT in the manifest).
func (b *fakeBroker) allowUndeclared() {
	b.m.Connect.Relay[opRaiseHold] = relayOpSpec{Method: "POST", Path: "/payment-intents/{param:id}/amount", BodyMax: 256,
		BodyFields: []string{"/amount/value", "/amount/currencyCode"}}
	b.m.Connect.Relay[opMatchedCard] = relayOpSpec{Method: "POST", Path: "/terminal-sessions", BodyMax: 1024,
		BodyFields: []string{"/terminalId", "/details/sessionType", "/details/matchedRefund/paymentIntentId", "/details/matchedRefund/amount/value", "/details/matchedRefund/amount/currencyCode"},
		BodyConst:  map[string]string{"/details/sessionType": "MatchedRefund"}}
}

func (b *fakeBroker) refuse(code string) ([]byte, int32) {
	j := errBody(code)
	return j, int32(len(j))
}

func ptr(m map[string]any, p string) any {
	var cur any = m
	for _, part := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		mm, _ := cur.(map[string]any)
		cur = mm[part]
	}
	return cur
}

// leaves are the JSON pointers of a body's values.
func leaves(m map[string]any, at string) map[string]bool {
	out := map[string]bool{}
	for k, v := range m {
		if sub, ok := v.(map[string]any); ok && len(sub) > 0 {
			maps.Copy(out, leaves(sub, at+"/"+k))
		} else {
			out[at+"/"+k] = true
		}
	}
	return out
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func (b *fakeBroker) providerCall(provider, op string, in []byte) ([]byte, int32) {
	b.log = append(b.log, op)
	if b.hook != nil {
		b.hook(op)
	}
	if b.down {
		return nil, -3
	}
	if b.drop[op] > 0 {
		b.drop[op]--
		return b.refuse("provider_unavailable") // never reached Dojo, but the plugin cannot know that
	}
	if provider != "dojo" {
		return nil, -4
	}
	spec, ok := b.m.Connect.Relay[op]
	if !ok {
		return b.refuse("op_not_allowed")
	}
	if !b.connect {
		return b.refuse("not_connected")
	}
	var env struct {
		Params         map[string]string `json:"params"`
		Query          map[string]string `json:"query"`
		Body           map[string]any    `json:"body"`
		IdempotencyKey string            `json:"idempotency_key"`
	}
	dec := json.NewDecoder(bytes.NewReader(in))
	dec.DisallowUnknownFields()
	if dec.Decode(&env) != nil {
		return b.refuse("invalid_request")
	}
	path := spec.Path
	names := paramRe.FindAllStringSubmatch(path, -1)
	if len(names) != len(env.Params) {
		return b.refuse("invalid_request")
	}
	for _, n := range names {
		v := env.Params[n[1]]
		if !relayValRe.MatchString(v) {
			return b.refuse("invalid_request")
		}
		path = strings.ReplaceAll(path, n[0], v)
	}
	q := url.Values{}
	for k, v := range env.Query {
		if !contains(spec.Query, k) || !relayValRe.MatchString(v) {
			return b.refuse("invalid_request")
		}
		q.Set(k, v)
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var body any
	if env.Body != nil {
		j, _ := json.Marshal(env.Body)
		if spec.BodyMax == 0 || len(j) > spec.BodyMax {
			return b.refuse("invalid_request")
		}
		if len(spec.BodyFields) == 0 {
			b.f.t.Errorf("%s: an open body", op) // every body of this plugin is a closed list
		}
		for p := range leaves(env.Body, "") {
			if !contains(spec.BodyFields, p) {
				return b.refuse("invalid_request")
			}
		}
		for p, want := range spec.BodyConst {
			if ptr(env.Body, p) != want {
				return b.refuse("invalid_request")
			}
		}
		body = env.Body
		b.sent = append(b.sent, op+" "+string(j))
	} else if spec.BodyMax > 0 && spec.Method != "GET" && op != "intent_cancel" {
		return b.refuse("invalid_request")
	}
	if (spec.Idempotency != "") != (env.IdempotencyKey != "") {
		return b.refuse("invalid_request")
	}
	if spec.Binding != "" {
		if b.bind == nil || env.Body == nil {
			return b.refuse("binding_mismatch")
		}
		amt, _ := ptr(env.Body, spec.Amount).(float64)
		switch spec.Binding {
		case "authorize":
			cur, _ := ptr(env.Body, spec.Currency).(string)
			if int64(amt) != b.bind.amount || !strings.EqualFold(cur, b.bind.currency) {
				return b.refuse("binding_mismatch")
			}
		case "refund":
			// core: the op runs only inside a refund dispatch, on the tender's own payment
			if int64(amt) < 1 || int64(amt) > b.bind.maxRefund || (env.Params["id"] != b.bind.refundPI && b.bind.refundPI != "*") {
				return b.refuse("binding_mismatch")
			}
		}
	}
	hdr := map[string]string{"Authorization": "Basic " + keyTest}
	for k, v := range b.m.Connect.Headers {
		hdr[k] = v
	}
	if strings.HasPrefix(path, "/terminal") {
		hdr["software-house-id"], hdr["reseller-id"] = "softwareHouse1", "reseller1"
	}
	if spec.Idempotency != "" {
		hdr[spec.Idempotency] = env.IdempotencyKey
		b.keys = append(b.keys, env.IdempotencyKey)
	}
	var rd io.Reader
	if body != nil {
		j, _ := json.Marshal(body)
		rd = bytes.NewReader(j)
	}
	req, _ := http.NewRequest(spec.Method, b.f.srv.URL+path, rd)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := noKeepAlive.Do(req)
	if err != nil {
		return b.refuse("provider_unavailable")
	}
	out, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if b.after != nil {
		b.after(op)
	}
	if b.lose == op {
		if b.loseN--; b.loseN <= 0 {
			b.lose = ""
		}
		return b.refuse("provider_unavailable") // the cloud's "outcome unknown"
	}
	ans := map[string]any{"status": resp.StatusCode, "body": json.RawMessage("null")}
	if t := bytes.TrimSpace(out); len(t) > 0 && json.Valid(t) {
		ans["body"] = json.RawMessage(t)
	}
	j, _ := json.Marshal(ans)
	return j, int32(len(j))
}

func (b *fakeBroker) bindAuthorize(amount int64, currency string) {
	b.bind = &struct {
		amount, maxRefund  int64
		currency, refundPI string
	}{amount: amount, currency: currency}
}

func (b *fakeBroker) bindRefund(max int64, pi string) {
	b.bind = &struct {
		amount, maxRefund  int64
		currency, refundPI string
	}{maxRefund: max, refundPI: pi}
}

func (f *fakeDojo) refundedShown(in *fIntent) any {
	if f.nullRefunded {
		return nil
	}
	return in.Refunded
}
