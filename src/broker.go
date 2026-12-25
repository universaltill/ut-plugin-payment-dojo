package main

// The plugin's only route to Dojo: core's payment_provider_call through the
// Universal Till cloud relay (ADR-0265 s1, custody relay). The plugin holds no
// Dojo key, builds no Dojo URL and sets no header: it sends Dojo's own request
// bodies as relay ops that manifest.json connect.relay lists, and the cloud
// adds the shop's key, the fixed headers and the host. Core adds the payment
// binding (the amount it is charging, the most a tender can refund); the
// plugin never does.
//
// This file is the translation layer: the payment flow (authorize.go,
// refund.go, readers.go) speaks small semantic ops; call() turns each one into
// a relay request {params, query, body, idempotency_key} and maps Dojo's answer
// {status, body} back to semantic fields. Only the fields the flow needs are
// kept: never a card number, name, address or customer. Untagged so `go test`
// covers it; main.go (wasip1) wires the host.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

// brokerAPI is the host function: rc < 0 is a host code (-2 not permitted,
// -3 internal/oversize, -4 bad args); otherwise the body is core's answer,
// the cloud relay's {status, body} or {"error":{"code":"..."}}.
type brokerAPI interface {
	providerCall(provider, op string, body []byte) ([]byte, int32)
}

type clock interface {
	now() time.Time
	sleep(time.Duration)
}

// Semantic ops, each the name of a relay op in manifest.json connect.relay.
const (
	opTerminalsList = "terminals_list"
	opIntentCreate  = "intent_create"
	// The same Dojo call with other closed bodies: an ordinary sale can carry
	// neither a hold nor a tip question.
	opIntentCreateTips = "intent_create_tips"
	opIntentCreateHold = "intent_create_hold"
	opIntentGet        = "intent_get"
	opIntentCancel     = "intent_cancel"
	opSessionCreate    = "session_create"
	opSessionGet       = "session_get"
	opSessionCancel    = "session_cancel"
	opRefund           = "refund"
	opSignature        = "session_signature"
	opCapture          = "intent_capture"
	opReversal         = "intent_reversal"

	// No till seam yet (ut-docs#8576, #8577): these ops are NOT in the
	// manifest, so the cloud refuses them. docs/capability-matrix.md.
	opRaiseHold   = "intent_amount"
	opMatchedCard = "session_refund_matched"

	provider   = "dojo"
	apiVersion = "2026-02-27" // the API version this plugin was written against (the cloud sends the header)
)

type brokerError struct {
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
}

func errCode(raw []byte) string {
	var e brokerError
	if json.Unmarshal(raw, &e) != nil {
		return ""
	}
	return e.Error.Code
}

func decode(raw []byte, into any) error { return json.Unmarshal(raw, into) }

func errBody(code string) []byte { return []byte(`{"error":{"code":"` + code + `"}}`) }

// call runs one semantic op through the relay. ok=false: no answer at all (a
// host code or an empty or unreadable reply), so the outcome is unknown. An
// answer that proves a refusal is ok=true with the code in errCode(raw).
func call(b brokerAPI, op string, in any) (raw []byte, ok bool) {
	j, err := json.Marshal(in)
	if err != nil {
		return nil, false
	}
	var m map[string]any
	_ = json.Unmarshal(j, &m)
	env, bad := toRelay(op, m)
	if bad != "" {
		return errBody(bad), true // refused here: nothing was sent
	}
	req, err := json.Marshal(env)
	if err != nil {
		return nil, false
	}
	out, rc := b.providerCall(provider, op, req)
	if rc == -2 || rc == -4 {
		return errBody("not_configured"), true // core refused before it sent anything
	}
	if rc < 0 || len(out) == 0 {
		return nil, false
	}
	if code := errCode(out); code != "" {
		return errBody(relayCode(code)), true
	}
	var a struct {
		Status int             `json:"status"`
		Body   json.RawMessage `json:"body"`
	}
	if json.Unmarshal(out, &a) != nil || a.Status == 0 {
		return nil, false
	}
	if op == opTerminalsList && a.Status == 200 {
		return terminalsAnswer(a.Body, str(m, "tid")), true
	}
	return fromRelay(op, a.Status, a.Body), true
}

// relayCode maps a refusal by core or the cloud relay (never Dojo's) to the
// semantic code the flow reads. Only a code that proves nothing was sent may
// become a decline; the rest is "offline" (a lost reply: outcome unknown).
func relayCode(code string) string {
	switch code {
	case "provider_unavailable", "internal_error":
		return "offline" // the request may have reached Dojo
	case "token_unavailable", "rate_limited", "invalid_request":
		return "provider_unavailable" // refused before anything was sent
	case "not_connected", "needs_reconnect", "not_supported", "op_not_allowed", "mode_unknown", "not_enrolled":
		return "not_configured"
	}
	return code
}

// relayEnv is the request core forwards to the cloud relay.
type relayEnv struct {
	Params         map[string]string `json:"params,omitempty"`
	Query          map[string]string `json:"query,omitempty"`
	Body           map[string]any    `json:"body,omitempty"`
	IdempotencyKey string            `json:"idempotency_key,omitempty"`
}

func str(m map[string]any, k string) string { s, _ := m[k].(string); return s }
func num(m map[string]any, k string) int64  { f, _ := m[k].(float64); return int64(f) }

// idRe is what a Dojo id (pi_..., ts_..., re_...) looks like; it goes into a
// path, so nothing else is ever sent there.
var idRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func moneyBody(v int64, cur string) map[string]any {
	return map[string]any{"value": v, "currencyCode": strings.ToUpper(cur)}
}

// toRelay builds the Dojo request of a semantic op. bad != "" refuses it
// before any call.
func toRelay(op string, m map[string]any) (relayEnv, string) {
	id := str(m, "id")
	needID := func() bool { return !idRe.MatchString(id) }
	switch op {
	case opTerminalsList:
		return relayEnv{}, ""
	case opIntentCreate, opIntentCreateTips, opIntentCreateHold:
		body := map[string]any{
			"amount":      moneyBody(num(m, "amount_minor"), str(m, "currency")),
			"reference":   str(m, "merchant_reference"),
			"captureMode": "Auto",
		}
		if op == opIntentCreateHold {
			// Required for Manual: what happens to a hold nobody captures.
			body["captureMode"], body["autoExpireAction"], body["autoExpireIn"] = "Manual", "Release", holdLife
		}
		if op == opIntentCreateTips {
			body["config"] = map[string]any{"payment": map[string]any{"tipsAllowed": true}}
		}
		return relayEnv{IdempotencyKey: str(m, "idempotency_key"), Body: body}, ""
	case opSignature:
		if needID() {
			return relayEnv{}, "invalid_request"
		}
		return relayEnv{Params: map[string]string{"id": id}, Body: map[string]any{"accepted": m["accepted"] == true}}, ""
	case opCapture:
		if needID() || num(m, "amount_minor") <= 0 {
			return relayEnv{}, "invalid_request"
		}
		return relayEnv{Params: map[string]string{"id": id}, Body: map[string]any{"amount": num(m, "amount_minor")}}, ""
	case opRaiseHold:
		if needID() || num(m, "amount_minor") <= 0 {
			return relayEnv{}, "invalid_request"
		}
		return relayEnv{Params: map[string]string{"id": id},
			Body: map[string]any{"amount": moneyBody(num(m, "amount_minor"), str(m, "currency"))}}, ""
	case opMatchedCard:
		term, ok := dojoTerminal(str(m, "terminal_id"))
		if !ok {
			return relayEnv{}, "invalid_reader"
		}
		if !idRe.MatchString(str(m, "intent_id")) {
			return relayEnv{}, "invalid_request"
		}
		return relayEnv{Body: map[string]any{"terminalId": term, "details": map[string]any{"sessionType": "MatchedRefund",
			"matchedRefund": map[string]any{"paymentIntentId": str(m, "intent_id"),
				"amount": moneyBody(num(m, "amount_minor"), str(m, "currency"))}}}}, ""
	case opIntentGet, opIntentCancel, opSessionGet, opSessionCancel, opReversal:
		if needID() {
			return relayEnv{}, "invalid_request"
		}
		return relayEnv{Params: map[string]string{"id": id}}, ""
	case opSessionCreate:
		term, ok := dojoTerminal(str(m, "terminal_id"))
		if !ok || !idRe.MatchString(str(m, "intent_id")) {
			return relayEnv{}, "invalid_reader"
		}
		return relayEnv{Body: map[string]any{
			"terminalId": term,
			"details": map[string]any{
				"sessionType": "Sale",
				"sale":        map[string]any{"paymentIntentId": str(m, "intent_id")},
			},
		}}, ""
	case opRefund:
		if !idRe.MatchString(str(m, "transaction_ref")) {
			return relayEnv{}, "invalid_request"
		}
		return relayEnv{IdempotencyKey: str(m, "idempotency_key"),
			Params: map[string]string{"id": str(m, "transaction_ref")}, // the payment intent
			Body:   map[string]any{"amount": num(m, "amount_minor"), "refundReason": "Refund from till"}}, ""
	}
	return relayEnv{}, "op_not_allowed"
}

// dojoFail maps a non-2xx Dojo answer: refused (nothing done) or lost. The
// answer's title and detail are never read: they can quote ids.
func dojoFail(op string, status int) []byte {
	create := op == opSessionCreate || op == opMatchedCard
	switch {
	case status == 401:
		return errBody("unauthorized")
	case (op == opCapture || op == opReversal || op == opRaiseHold) && status >= 400 && status < 500 && status != 408 && status != 429:
		return errBody("refused") // the caller reads the intent: it says what is true
	case status == 403 && op == opRefund:
		return errBody("refund_denied")
	case status == 403:
		return errBody("unauthorized")
	case status == 404 && create:
		return errBody("terminal_offline") // terminal unavailable: nothing created
	case status == 404 && op == opRefund:
		return errBody("not_refundable")
	case status == 404:
		return errBody("not_found")
	case status == 409 && create:
		return errBody("terminal_busy")
	case status == 422 && op == opSessionCancel:
		return errBody("cancel_too_late") // the card is already in: not an error
	case status == 400 && op == opRefund:
		return errBody("not_refundable")
	case status == 409 && op == opRefund:
		return errBody("offline") // not documented for refunds: unknown
	case (status == 400 || status == 422 || status == 429) && op != opRefund:
		return errBody("provider_unavailable") // refused: nothing created
	}
	return errBody("offline") // 5xx, 408, 409 on a refund, anything else: unknown
}

// fromRelay maps Dojo's answer to the semantic answer the flow reads.
func fromRelay(op string, status int, body json.RawMessage) []byte {
	if status < 200 || status > 299 {
		return dojoFail(op, status)
	}
	var m map[string]any
	if json.Unmarshal(body, &m) != nil || m == nil {
		return []byte(`{}`) // no readable answer: the flow treats it as unknown
	}
	out := map[string]any{}
	switch op {
	case opIntentCreate, opIntentCreateTips, opIntentCreateHold:
		out["id"], out["status"] = str(m, "id"), str(m, "status")
	case opIntentGet, opIntentCancel:
		out["id"], out["status"] = str(m, "id"), str(m, "status")
		out["amount_minor"], out["currency"] = amountOf(m, "amount")
		out["tip_minor"], _ = amountOf(m, "tipsAmount")
		out["total_minor"], _ = amountOf(m, "totalAmount")
		out["refunded_minor"] = num(m, "refundedAmount")
		_, out["refunded_known"] = m["refundedAmount"].(float64) // null or left out: Dojo does not say
		out["expires_at"] = str(m, "autoExpireAt")
		out["card"] = cardOf(m)
		caps := []map[string]any{}
		if l, _ := m["captures"].([]any); len(l) > 0 {
			for _, x := range l {
				cm, _ := x.(map[string]any)
				caps = append(caps, map[string]any{"amount": num(cm, "amount"), "status": str(cm, "status")})
			}
		}
		out["captures"] = caps
		sessions := []map[string]any{}
		hist, _ := m["terminalSessionHistory"].([]any)
		for _, h := range hist {
			hm, _ := h.(map[string]any)
			ts, _ := hm["terminalSession"].(map[string]any)
			if sid := str(ts, "id"); idRe.MatchString(sid) && len(sessions) < 16 {
				sessions = append(sessions, map[string]any{"id": sid, "status": str(ts, "status")})
			}
		}
		out["sessions"] = sessions
	case opSessionCreate, opSessionGet, opSessionCancel, opSignature, opMatchedCard:
		out["id"], out["status"] = str(m, "id"), str(m, "status")
		if t := slipOf(m); t != "" {
			out["receipt"] = t
		}
	case opCapture:
		out["id"] = str(m, "captureId")
	case opReversal:
		out["id"] = str(m, "reversalId")
	case opRefund:
		out["id"] = str(m, "refundId")
	}
	j, _ := json.Marshal(out)
	return j
}

func amountOf(m map[string]any, k string) (int64, string) {
	a, _ := m[k].(map[string]any)
	return num(a, "value"), strings.ToUpper(str(a, "currencyCode"))
}

// terminalsAnswer keeps, per machine, only the registry id, a label and the
// state. Never the TID (it is printed on the machine and is a merchant
// identifier), the update time or anything else.
//
// tid != "": only the machine with that TID; the TID itself stays here.
func terminalsAnswer(body json.RawMessage, tid string) []byte {
	var list []map[string]any
	if json.Unmarshal(body, &list) != nil {
		return []byte(`{}`)
	}
	rows := []map[string]any{}
	for _, t := range list {
		ref, ok := readerRef(str(t, "id"))
		if !ok || len(rows) >= maxMachines {
			continue
		}
		if props, _ := t["properties"].(map[string]any); tid != "" && !strings.EqualFold(str(props, "tid"), tid) {
			continue
		}
		rows = append(rows, map[string]any{"id": ref, "label": "Dojo card machine " + maskTerminal(str(t, "id")), "state": stateOf(str(t, "status"))})
	}
	j, _ := json.Marshal(map[string]any{"terminals": rows})
	return j
}

// maskTerminal is the last four characters of the machine id, for the label.
func maskTerminal(id string) string {
	if len(id) < 4 {
		return ""
	}
	return "..." + id[len(id)-4:]
}

// stateOf maps Dojo's terminal status (enum Available | Offline | InUse) to a
// reader state. Any other word is "unknown", which stays selectable.
func stateOf(status string) string {
	switch status {
	case "Available":
		return "ready"
	case "InUse":
		return "busy"
	case "Offline":
		return "offline"
	}
	return "unknown"
}

// ---- reader ids ----
//
// Core's card reader registry keeps a reader id of the shape
// <prefix>_<letters and digits>. Dojo's terminal ids are documented as
// tm_<24 hex> (production) and tm_sandbox_<24 hex> (sandbox) and contain an
// underscore, so they are carried reversibly: "dt_" + the rest, or "ds_" +
// the rest for a sandbox terminal. Dojo's schema example is tm_sandbox_amxm22C23,
// so the rest is letters and digits, not only hex.

var (
	termProdRe = regexp.MustCompile(`^tm_([A-Za-z0-9]{1,64})$`)
	termSandRe = regexp.MustCompile(`^tm_sandbox_([A-Za-z0-9]{1,64})$`)
	refProdRe  = regexp.MustCompile(`^dt_([A-Za-z0-9]{1,64})$`)
	refSandRe  = regexp.MustCompile(`^ds_([A-Za-z0-9]{1,64})$`)
	registryRe = regexp.MustCompile(`^[a-z][a-z0-9]{0,15}_[A-Za-z0-9]{1,64}$`)
)

func validRegistryID(s string) bool { return registryRe.MatchString(s) }

func readerRef(terminalID string) (string, bool) {
	if m := termProdRe.FindStringSubmatch(terminalID); m != nil {
		return "dt_" + m[1], true
	}
	if m := termSandRe.FindStringSubmatch(terminalID); m != nil {
		return "ds_" + m[1], true
	}
	return "", false
}

// dojoTerminal is the Dojo terminal id of a registry id (readerRef reversed).
func dojoTerminal(ref string) (string, bool) {
	if m := refProdRe.FindStringSubmatch(ref); m != nil {
		return "tm_" + m[1], true
	}
	if m := refSandRe.FindStringSubmatch(ref); m != nil {
		return "tm_sandbox_" + m[1], true
	}
	return "", false
}

// idemKey makes an idempotency key from any id: the event id is ~65 chars and
// contains ':' for a reversal, so it is hashed, never truncated.
func idemKey(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return "ut-" + hex.EncodeToString(h.Sum(nil))[:40]
}

// shortRef is a payment intent's merchant reference ("reference", required).
func shortRef(parts ...string) string {
	return "ur-" + idemKey(parts...)[3:27]
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
