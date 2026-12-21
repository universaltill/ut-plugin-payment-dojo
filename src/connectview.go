package main

// The Dojo connection card for slot payments.providers (Settings > Payments >
// Card readers, ADR-0266). Dojo is linked with the shop's own API key, and the
// key is pasted on my.universaltill.com's Payments page (ADR-0273), never on the till: the
// owner rule is no secret on the till, and the cloud seals the key (flow
// api_key, custody relay). So this card only SHOWS the state and offers
// Disconnect (manager PIN). It talks to the cloud through payment_connect
// ("dojo", op, json) with the generic ops status and disconnect; it has no
// field, no start and never sees a key.
//
// Only a whitelist of fields is read from an answer: a leaking engine is
// dropped. The answer words are core's (universal-till main,
// internal/plugins/wasm_paybroker_connect.go "status", read 2026-12-21):
// credential_source is the plugin's setting ("app" when connected) and
// health.failure is paybroker.FailureRefused ("refused") when the cloud
// reported the install needs_reconnect or mode_mismatch (custody.go).
// GAP (core, not this plugin): for the api_key flow there is no till flow, so
// nothing in core sets credential_source to "app" (only confirm and a flow
// status do) and relay health learns the install state only from a flow
// status. Until core reads the api_key grant state on "status", this card
// says "not connected" for a connected shop and never shows "lost".

import (
	"encoding/json"
	"strings"
	"time"
)

const (
	connView     = "com.universaltill.payment-dojo.setup" // the entry's view: <plugin-id>.setup
	connProvider = "dojo"
	connKey      = "connect_notice" // ONE bounded storage key
	idleRefresh  = 10
	liveRefresh  = 30
	noticeTTLs   = int64(60)
)

type connectHost interface {
	// connect is payment_connect(provider, op, json). A negative rc is a host
	// code (-2 refused, -3 internal, -4 bad args).
	connect(provider, op string, req []byte) ([]byte, int32)
}

type connCtx struct {
	host connectHost
	kv   kvStore
	now  func() time.Time
}

type uiEvent struct {
	Type     string
	View     string
	Action   string
	Approved bool // core's manager-PIN approval rode on this action
}

func parseUIEvent(raw []byte) uiEvent {
	var e struct {
		Type    string `json:"type"`
		Payload struct {
			View     string `json:"view"`
			Action   string `json:"action"`
			Approved *struct {
				By string `json:"by"`
			} `json:"approved"`
		} `json:"payload"`
	}
	_ = json.Unmarshal(raw, &e)
	return uiEvent{Type: e.Type, View: e.Payload.View, Action: e.Payload.Action,
		Approved: e.Payload.Approved != nil && e.Payload.Approved.By != ""}
}

type connNotice struct {
	Code string `json:"c"`
	At   int64  `json:"at"`
}

func (c *connCtx) notice() string {
	var n connNotice
	_ = json.Unmarshal([]byte(c.kv.get(connKey)), &n)
	if n.Code == "" || c.now().Unix()-n.At > noticeTTLs {
		return ""
	}
	return n.Code
}

func (c *connCtx) say(code string) {
	b, _ := json.Marshal(connNotice{Code: code, At: c.now().Unix()})
	if err := c.kv.put(connKey, b); err != nil {
		logf("connect: could not keep the notice: %v", err)
	}
}

// connAnswer is the whitelist of what an op answer may carry into the view.
type connAnswer struct {
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
	AccountSuffix    string `json:"account_suffix"` // already masked by the engine
	Mode             string `json:"mode"`
	CredentialSource string `json:"credential_source"`
	Health           struct {
		Failure string `json:"failure"`
	} `json:"health"`
}

// call runs one op. code is "" on success, "refused" for a host refusal,
// "host_error" for any other host code, else the error code of the answer.
func (c *connCtx) call(op string, req map[string]any) (a connAnswer, code string) {
	body, _ := json.Marshal(req)
	out, rc := c.host.connect(connProvider, op, body)
	switch {
	case rc == -2:
		return a, "refused"
	case rc < 0:
		return a, "host_error"
	}
	if json.Unmarshal(out, &a) != nil {
		return connAnswer{}, "host_error"
	}
	return a, a.Error.Code
}

// noticeFor maps a cloud/broker failure code to a notice code.
func noticeFor(code string) string {
	switch code {
	case "refused", "device_role_forbidden", "device_role_unrecorded", "device_role_unconfirmed", "http_403":
		return "role"
	case "offline", "provider_unavailable", "host_error", "rate_limited", "http_429":
		return "offline"
	case "not_enrolled":
		return "not_enrolled"
	case "not_supported", "http_501":
		return "not_supported"
	case "not_configured":
		return "not_configured"
	}
	if strings.HasPrefix(code, "http_5") {
		return "offline"
	}
	return "failed"
}

// maskSuffix keeps at most the last 8 characters of an engine-masked suffix.
func maskSuffix(s string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) == 0 {
		return ""
	}
	if len(r) > 8 {
		r = r[len(r)-8:]
	}
	return "..." + string(r)
}

// ---- document building ----

type component = map[string]any

func tKey(k string) map[string]string { return map[string]string{"key": "payment_dojo.connect." + k} }
func tLit(s string) map[string]string { return map[string]string{"literal": s} }

func btn(action, label, style string) component {
	return component{"type": "button", "action": action, "label": tKey(label), "style": style}
}

func withApproval(b component, summary string, ctx ...string) component {
	b["approve"] = "manager"
	b["approve_summary"] = tKey(summary)
	if len(ctx) > 0 {
		var l []map[string]string
		for _, s := range ctx {
			l = append(l, tLit(s))
		}
		b["approve_context"] = l
	}
	return b
}

func tiles(pairs ...[2]string) component {
	var t []map[string]any
	for _, p := range pairs {
		t = append(t, map[string]any{"label": tKey(p[0]), "value": p[1]})
	}
	return component{"type": "stat_tiles", "tiles": t}
}

// docJSON encodes {"document": {...}}; no components = an empty list, which
// hides the card. No title: core draws the entry label as the card heading.
func docJSON(comps []component, refresh int) []byte {
	if comps == nil {
		comps = []component{}
	}
	d := map[string]any{"version": 1, "components": comps}
	if refresh > 0 && len(comps) > 0 {
		d["refresh"] = map[string]int{"every_s": refresh}
	}
	b, _ := json.Marshal(map[string]any{"document": d})
	return b
}

func noticeComp(code string) []component {
	if code == "" {
		return nil
	}
	return []component{{"type": "notice", "level": "error", "text": tKey("notice." + code)}}
}

// answer draws the card for one ui event.
func (c *connCtx) answer(ev uiEvent) []byte {
	if ev.View != connView {
		return docJSON(nil, 0)
	}
	if ev.Type == "ui.action.ask" {
		c.action(ev)
	}
	return c.render()
}

func (c *connCtx) action(ev uiEvent) {
	switch ev.Action {
	case "refresh": // "Check again": the redraw is the action
	case "disconnect":
		if !ev.Approved {
			c.say("not_approved")
			return
		}
		if _, code := c.call("disconnect", map[string]any{"has_own_key": false}); code != "" {
			n := noticeFor(code)
			if n == "failed" {
				n = "disconnect_failed"
			}
			logf("connect: disconnect failed: %s", n)
			c.say(n)
		}
	default:
		c.say("failed")
	}
}

func (c *connCtx) render() []byte {
	a, code := c.call("status", map[string]any{})
	if code == "refused" {
		return docJSON(nil, 0) // additional till, kiosk or reader app: no card
	}
	notice := c.notice()
	if code != "" {
		if notice == "" {
			notice = noticeFor(code)
		}
		return docJSON(noticeComp(notice), idleRefresh) // could not look: say so, retry
	}
	if a.CredentialSource != "app" {
		comps := []component{{"type": "text", "text": tKey("not_connected")}} // the status line first
		comps = append(comps, noticeComp(notice)...)
		comps = append(comps,
			component{"type": "text", "text": tKey("intro")},
			btn("refresh", "check", "secondary"))
		return docJSON(comps, idleRefresh)
	}
	lost := a.Health.Failure == "refused" // the cloud says Dojo no longer accepts the key
	line := "connected"
	if lost {
		line = "lost"
	}
	comps := []component{{"type": "text", "text": tKey(line)}}
	comps = append(comps, noticeComp(notice)...)
	var pairs [][2]string
	suffix := maskSuffix(a.AccountSuffix)
	if suffix != "" {
		pairs = append(pairs, [2]string{"account", suffix})
	}
	switch a.Mode {
	case "test", "live":
		pairs = append(pairs, [2]string{"mode", a.Mode})
	}
	if len(pairs) > 0 {
		comps = append(comps, tiles(pairs...))
	}
	var ctx []string
	if suffix != "" {
		ctx = []string{suffix}
	}
	comps = append(comps,
		withApproval(btn("disconnect", "disconnect", "danger"), "approve_disconnect", ctx...),
		component{"type": "text", "text": tKey("disconnect_help")})
	return docJSON(comps, liveRefresh)
}
