package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type fakeConnect struct {
	answers map[string]string // op -> JSON answer
	rc      map[string]int32
	calls   []string
	reqs    []string
}

func (f *fakeConnect) connect(provider, op string, req []byte) ([]byte, int32) {
	f.calls = append(f.calls, provider+"/"+op)
	f.reqs = append(f.reqs, string(req))
	if rc := f.rc[op]; rc < 0 {
		return nil, rc
	}
	return []byte(f.answers[op]), 1
}

func newCard(f *fakeConnect) *connCtx {
	return &connCtx{host: f, kv: newKV(), now: func() time.Time { return t0 }}
}

func view(action string, approved bool) uiEvent {
	t := "ui.view.ask"
	if action != "" {
		t = "ui.action.ask"
	}
	return uiEvent{Type: t, View: connView, Action: action, Approved: approved}
}

func doc(t *testing.T, raw []byte) map[string]any {
	var d struct {
		Document map[string]any `json:"document"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	return d.Document
}

func TestCardNotConnectedExplainsMyAndHasNoKeyField(t *testing.T) {
	f := &fakeConnect{answers: map[string]string{"status": `{"credential_source":"none"}`}}
	raw := string(newCard(f).answer(view("", false)))
	for _, bad := range []string{`"input"`, `"field"`, `"password"`, `"start"`} {
		if strings.Contains(raw, bad) {
			t.Fatalf("the till never takes a key: %s in %s", bad, raw)
		}
	}
	if !strings.Contains(raw, "payment_dojo.connect.not_connected") || !strings.Contains(raw, "payment_dojo.connect.intro") {
		t.Fatalf("status line and the way to connect: %s", raw)
	}
	comps := doc(t, []byte(raw))["components"].([]any)
	if comps[0].(map[string]any)["text"].(map[string]any)["key"] != "payment_dojo.connect.not_connected" {
		t.Fatal("the status line comes first")
	}
}

func TestCardConnectedShowsMaskedAccountModeAndManagerGatedDisconnect(t *testing.T) {
	f := &fakeConnect{answers: map[string]string{"status": `{"credential_source":"app","account_suffix":"abcdef0123456789","mode":"test","api_key":"sk_sandbox_LEAK","access_token":"x"}`}}
	raw := string(newCard(f).answer(view("", false)))
	if strings.Contains(raw, "sk_sandbox") || strings.Contains(raw, "access_token") || strings.Contains(raw, "abcdef01234") {
		t.Fatalf("only whitelisted, masked fields: %s", raw)
	}
	if !strings.Contains(raw, "...23456789") || !strings.Contains(raw, `"test"`) {
		t.Fatalf("masked suffix and mode: %s", raw)
	}
	if !strings.Contains(raw, `"approve":"manager"`) {
		t.Fatalf("disconnect needs a manager: %s", raw)
	}
}

func TestCardDisconnectNeedsApprovalThenCallsTheCloud(t *testing.T) {
	f := &fakeConnect{answers: map[string]string{"status": `{"credential_source":"app"}`, "disconnect": `{"credential_source":"none"}`}}
	c := newCard(f)
	raw := string(c.answer(view("disconnect", false)))
	if contains(f.calls, "dojo/disconnect") || !strings.Contains(raw, "notice.not_approved") {
		t.Fatalf("no approval, no call: %v %s", f.calls, raw)
	}
	c.answer(view("disconnect", true))
	if !contains(f.calls, "dojo/disconnect") {
		t.Fatalf("approved: must call disconnect, got %v", f.calls)
	}
}

func TestCardDisconnectFailureAndLostKey(t *testing.T) {
	f := &fakeConnect{answers: map[string]string{
		"status":     `{"credential_source":"app","health":{"failure":"refused"}}`,
		"disconnect": `{"error":{"code":"failed"}}`}}
	raw := string(newCard(f).answer(view("disconnect", true)))
	if !strings.Contains(raw, "notice.disconnect_failed") || !strings.Contains(raw, "connect.lost") {
		t.Fatalf("want a failure notice and the lost line: %s", raw)
	}
}

func TestCardHidesOnAdditionalTillAndSaysWhyWhenCloudIsDown(t *testing.T) {
	f := &fakeConnect{rc: map[string]int32{"status": -2}}
	if comps := doc(t, newCard(f).answer(view("", false)))["components"].([]any); len(comps) != 0 {
		t.Fatalf("a refused till shows no card, got %v", comps)
	}
	f = &fakeConnect{answers: map[string]string{"status": `{"error":{"code":"not_supported"}}`}}
	if raw := string(newCard(f).answer(view("", false))); !strings.Contains(raw, "notice.not_supported") {
		t.Fatalf("501 must be said plainly: %s", raw)
	}
	f = &fakeConnect{rc: map[string]int32{"status": -3}}
	if raw := string(newCard(f).answer(view("", false))); !strings.Contains(raw, "notice.offline") {
		t.Fatalf("host error = offline notice: %s", raw)
	}
}

func TestCardIgnoresOtherViewsAndUnknownActions(t *testing.T) {
	f := &fakeConnect{answers: map[string]string{"status": `{"credential_source":"none"}`}}
	c := newCard(f)
	if comps := doc(t, c.answer(uiEvent{Type: "ui.view.ask", View: "other.view"}))["components"].([]any); len(comps) != 0 || len(f.calls) != 0 {
		t.Fatal("another view is not ours")
	}
	if raw := string(c.answer(view("start", true))); !strings.Contains(raw, "notice.failed") {
		t.Fatalf("an unknown action (there is no start) is refused: %s", raw)
	}
}

func TestEveryLocaleKeyTheCardAndManifestUseExists(t *testing.T) {
	en := loadLocale(t)
	for _, k := range []string{"title", "not_connected", "intro", "check", "connected", "lost", "account", "mode", "disconnect",
		"approve_disconnect", "disconnect_help", "notice.role", "notice.offline", "notice.not_enrolled", "notice.not_supported",
		"notice.not_configured", "notice.not_approved", "notice.disconnect_failed", "notice.failed"} {
		if en["payment_dojo.connect."+k] == "" {
			t.Errorf("locales/en.json lacks payment_dojo.connect.%s", k)
		}
	}
	for _, k := range []string{"payment_dojo.credential_source.label", "payment_dojo.credential_source.help"} {
		if en[k] == "" {
			t.Errorf("locales/en.json lacks %s", k)
		}
	}
}
