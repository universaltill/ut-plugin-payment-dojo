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
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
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

type fIntent struct {
	ID, Status, Cur, Ref, Auth string
	Amount, Tips, Refunded     int64
	Sessions                   []string
}

type fSession struct {
	ID, Intent, Term string
	Script           []string
	I                int
	Status           string
	Presented        bool
}

type fakeDojo struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	intents  map[string]*fIntent
	sessions map[string]*fSession
	order    []string // session ids, creation order
	byKey    map[string]string
	refunds  map[string]string
	next     int
	tip      int64
	reqs     []string // "METHOD path" only, never a body or a header
	noIdemp  bool     // the intent create ignores idempotencyKey (the docs name it only for refunds)
	denyAll  int      // when set, every call answers this status (401: a bad key)
	short    int64    // the captured amount is this much below the intent (a short capture)
	termStat map[string]string
	// nextScript, when set, is the script of the next session created (then cleared).
	nextScript []string
	// newestFirst lists terminalSessionHistory newest first: the order is not documented [U].
	newestFirst bool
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
		h := map[string]any{"terminalSession": map[string]any{"id": s.ID, "status": s.Status, "terminalId": s.Term}}
		if f.newestFirst {
			hist = append([]any{h}, hist...)
		} else {
			hist = append(hist, h)
		}
	}
	out := map[string]any{"id": in.ID, "status": in.Status, "captureMode": "Auto", "reference": in.Ref,
		"amount": money(in.Amount, in.Cur), "tipsAmount": money(in.Tips, in.Cur),
		"totalAmount": money(in.Amount+in.Tips, in.Cur), "refundedAmount": in.Refunded,
		"terminalSessionHistory": hist}
	if in.Status == "Captured" || in.Status == "Refunded" {
		out["paymentDetails"] = map[string]any{"authCode": in.Auth, "card": map[string]any{"cardType": "VISA", "last4PAN": "4242"}}
	}
	return out
}

func (f *fakeDojo) sessionJSON(s *fSession) map[string]any {
	return map[string]any{"id": s.ID, "terminalId": s.Term, "status": s.Status,
		"notificationEvents": []any{map[string]any{"notificationType": "PresentCard"}},
		"statusEvents":       []any{}, "details": map[string]any{"sessionType": "Sale", "sale": map[string]any{"paymentIntentId": s.Intent}}}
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
				"properties": map[string]any{"tid": "99999999"}, "updatedAt": "2026-12-17T10:00:00Z"})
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
		if v <= 0 || (cur != "GBP" && cur != "EUR") || ref == "" || body["captureMode"] != "Auto" {
			problem(w, 400, "One or more validation errors occurred.")
			return
		}
		in := &fIntent{ID: f.id("pi"), Status: "Created", Cur: cur, Ref: ref, Amount: int64(v)}
		f.intents[in.ID] = in
		if key != "" {
			f.byKey[key] = in.ID
		}
		writeJSON(w, 200, f.intentJSON(in))
	case len(parts) == 2 && parts[0] == "payment-intents" && r.Method == "GET":
		in := f.intents[parts[1]]
		if in == nil {
			problem(w, 404, "not found")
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
		default:
			problem(w, 404, "not found")
		}
	case len(parts) == 3 && parts[0] == "payment-intents" && parts[2] == "refunds" && r.Method == "POST":
		key := r.Header.Get("idempotencyKey")
		in := f.intents[parts[1]]
		am, _ := body["amount"].(float64)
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
	default:
		problem(w, 404, "no such route")
	}
}

func (f *fakeDojo) advance(s *fSession) {
	if s.I < len(s.Script) {
		s.Status = s.Script[s.I]
		s.I++
	}
	if s.Status == "Initiated" && s.I >= 2 {
		s.Presented = true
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
	Method      string   `json:"method"`
	Path        string   `json:"path"`
	Query       []string `json:"query"`
	BodyMax     int      `json:"body_max"`
	Idempotency string   `json:"idempotency_header"`
	Binding     string   `json:"binding"`
	Amount      string   `json:"amount"`
	Currency    string   `json:"currency"`
	Roles       []string `json:"roles"`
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
	log  []string
	keys []string
	sent []string
}

func newBroker(f *fakeDojo, m manifestFile) *fakeBroker {
	return &fakeBroker{f: f, m: m, connect: true}
}

var noKeepAlive = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}

var (
	relayValRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	paramRe    = regexp.MustCompile(`\{param:([a-z_]+)\}`)
)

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
