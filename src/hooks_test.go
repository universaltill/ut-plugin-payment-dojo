package main

// The hooks beside the sale and the refund, against the fake Dojo
// (payment-provider-contract.md, core seams of 2026-12-24).

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

var allOn = options{manualTID: true, receipts: true, signature: true, holds: true, cardRefunds: true}

func asMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return m
}

func (r *rig) status(t *testing.T, ev string, amount int64) map[string]any {
	t.Helper()
	return asMap(t, statusAnswer(r.b, r.clk, r.st, eventPayload{Kind: "authorize", AuthorizeRequestID: ev, Amount: amount, Currency: "GBP"}))
}

func (r *rig) cancel(t *testing.T, ev string) map[string]any {
	t.Helper()
	return asMap(t, cancelAnswer(r.b, r.clk, r.st, eventPayload{AuthorizeRequestID: ev}))
}

// during runs f once when the authorize has read the session n times.
func (r *rig) during(n int, f func()) {
	r.b.hook = func(op string) {
		if op != opSessionGet {
			return
		}
		if n--; n == 0 {
			r.b.hook = nil
			f()
		}
	}
}

func TestPlanKeepsFiveSecondsAndNeverBelievesMoreThanTheContract(t *testing.T) {
	for wait, gate := range map[int]time.Duration{0: 29, 30: 29, 59: 29, 60: 55, 285: 280, 9999: 295, -5: 29} {
		p := planFor(wait)
		if p.gate != gate*time.Second || !(p.poll < p.hard && p.hard < p.gate) || p.hard+relayCallMax > p.gate && wait >= longWait {
			t.Errorf("%d: %+v", wait, p)
		}
	}
}

func TestALongWaitFollowsASlowCustomer(t *testing.T) {
	r := newRig(t)
	r.b.bindAuthorize(500, "GBP")
	r.f.nextScript = append(slicesOf("Initiated", 150), "Captured")
	c := &charger{b: r.b, clk: r.clk, st: r.st, start: r.clk.now(), req: request{Event: "e", Reader: refOK, Amount: 500, Currency: "GBP", Wait: 285}}
	if o := c.run(); !o.approved {
		t.Fatalf("got %+v after %v", o, r.clk.now().Sub(t0))
	}
}

func slicesOf(s string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}
	return out
}

func TestCancelWhileTheMachineWaits(t *testing.T) {
	r := newRig(t)
	r.f.nextScript = []string{}
	r.during(3, func() {
		if m := r.cancel(t, "evt-1"); m["ok"] != true || m["result"] != "requested" {
			t.Errorf("cancel: %v", m)
		}
	})
	if o := r.pay("evt-1", refHang, 500, "GBP"); o.approved || o.reason != declineCancelled {
		t.Fatalf("Dojo confirmed the cancel: %+v", o)
	}
	if m := r.cancel(t, "evt-1"); m["result"] != "already_ended" {
		t.Errorf("a late Cancel does nothing: %v", m)
	}
	if o := r.pay("evt-1", refOK, 500, "GBP"); !o.approved {
		t.Fatalf("the old Cancel must not cancel the next try: %+v", o)
	}
}

func TestCancelAfterTheCardIsInGoesOnAndIsPaid(t *testing.T) {
	r := newRig(t)
	r.f.nextScript = []string{"Initiated", "Initiated", "Initiated", "Initiated", "Captured"}
	r.during(4, func() {
		if m := r.cancel(t, "evt-1"); m["result"] != "too_late" {
			t.Errorf("cancel: %v", m)
		}
	})
	if o := r.pay("evt-1", refOK, 500, "GBP"); !o.approved {
		t.Fatalf("paid over a cancel is paid: %+v", o)
	}
}

func TestCancelBeforeAnythingIsOnTheMachineSendsNothing(t *testing.T) {
	r := newRig(t)
	r.b.hook = func(op string) {
		if op == opIntentCreate {
			r.b.hook = nil
			r.cancel(t, "evt-1")
		}
	}
	if o := r.pay("evt-1", refOK, 500, "GBP"); o.reason != declineCancelled || r.count("POST /terminal-sessions") != 0 {
		t.Fatalf("got %+v", o)
	}
	if o := r.pay("evt-1", refOK, 500, "GBP"); !o.approved {
		t.Fatalf("the next try: %+v", o)
	}
}

func TestCancelTouchesNoOtherPayment(t *testing.T) {
	r := newRig(t)
	r.f.nextScript = []string{"Initiated"}
	r.during(2, func() { r.cancel(t, "evt-2") })
	_ = r.pay("evt-1", refHang, 500, "GBP")
	if o := r.pay("evt-2", refOK, 500, "GBP"); o.reason != declineCancelled {
		t.Fatalf("evt-2 was cancelled before its start: %+v", o)
	}
	if m := asMap(t, cancelAnswer(r.b, r.clk, r.st, eventPayload{})); m["ok"] != true {
		t.Fatalf("never an error: %v", m)
	}
}

func TestStatusWhileTheAuthorizeRunsMakesNoCallAndWritesNothing(t *testing.T) {
	r := newRig(t)
	var seen map[string]any
	r.during(3, func() {
		calls, before := len(r.b.log), len(r.st.m)
		seen = r.status(t, "evt-1", 500)
		if len(r.b.log) != calls || len(r.st.m) != before {
			t.Error("the look made a call or wrote a file")
		}
	})
	_ = r.pay("evt-1", refOK, 500, "GBP")
	if seen["outcome"] != "pending" || seen["progress"] != onMachine {
		t.Fatalf("got %v", seen)
	}
}

func TestStatusSettlesAnUnknownPayment(t *testing.T) {
	type end struct{ session, outcome string }
	for _, e := range []end{{"Captured", "approved"}, {"Declined", "declined"}, {"Canceled", "cancelled"}, {"Expired", "pending"},
		{"SomethingNew", "pending"}, {"InitiateRequested", "pending"}} {
		r := newRig(t)
		if o := r.pay("evt-1", refSig, 500, "GBP"); o.reason != declineUnknown {
			t.Fatalf("setup: %+v", o)
		}
		s := r.f.sessions[r.f.order[0]]
		s.Script, s.I = []string{e.session}, 0
		m := r.status(t, "evt-1", 500)
		if m["outcome"] != e.outcome {
			t.Errorf("%s: want %s, got %v", e.session, e.outcome, m)
		}
		if e.outcome == "approved" && (m["amount"] != 500.0 || m["transaction_ref"] == "") {
			t.Errorf("approved must name the amount and the payment: %v", m)
		}
		if n := r.count("POST /terminal-sessions"); n != 1 {
			t.Errorf("status started a payment")
		}
	}
}

func TestStatusNeverApprovesAnotherAmount(t *testing.T) {
	r := newRig(t)
	if o := r.pay("evt-1", refOK, 500, "GBP"); !o.approved {
		t.Fatal(o)
	}
	if m := r.status(t, "evt-1", 400); m["outcome"] != "pending" {
		t.Fatalf("got %v", m)
	}
}

func TestStatusWithoutProofIsPendingAndNotFoundNeedsDojosAnswer(t *testing.T) {
	r := newRig(t)
	if m := r.status(t, "never-seen", 500); m["outcome"] != "pending" {
		t.Errorf("no record is no proof: %v", m)
	}
	r.b.drop = map[string]int{opSessionCreate: 2, opIntentGet: 1}
	if o := r.pay("evt-1", refOK, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("setup: %+v", o)
	}
	r.b.down = true
	if m := r.status(t, "evt-1", 500); m["outcome"] != "pending" {
		t.Errorf("Dojo did not answer: %v", m)
	}
	r.b.down = false
	if m := r.status(t, "evt-1", 500); m["outcome"] != "pending" {
		t.Errorf("a session request was sent: the history may not list it yet: %v", m)
	}
	if o := r.pay("evt-1", refOK, 500, "GBP"); !o.approved || r.count("POST /payment-intents") != 1 {
		t.Errorf("the same request goes on, on the same intent: %+v", o)
	}
	r2 := newRig(t)
	if o := r2.pay("evt-1", refExp, 500, "GBP"); o.reason != declineUnknown {
		t.Fatal(o)
	}
	r2.breakStorage("read")
	if m := r2.status(t, "evt-1", 500); m["outcome"] != "pending" {
		t.Errorf("unreadable record: %v", m)
	}
}

// A 409 on the repeat of a lost create may be about our own session.
func TestARefusedRepeatOfALostCreateKeepsTheIntent(t *testing.T) {
	r := newRig(t)
	r.b.lose, r.b.loseN = opSessionCreate, 1
	r.b.drop = map[string]int{opIntentGet: 1}
	if o := r.pay("evt-1", refHang, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("setup: %+v", o)
	}
	// Dojo's history does not show the session yet [U].
	in := r.f.intents[r.f.sessions[r.f.order[0]].Intent]
	hidden := in.Sessions
	r.b.hook = func(op string) {
		if op == opIntentGet {
			in.Sessions = nil
		} else {
			in.Sessions = hidden
		}
	}
	if o := r.pay("evt-1", refHang, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("got %+v", o)
	}
	r.b.hook, in.Sessions = nil, hidden
	if in.Status != "Created" {
		t.Fatalf("the intent of a live session was cancelled: %s", in.Status)
	}
	if a, found, _ := loadAttempt(r.st, "evt-1"); !found || a.Intent != in.ID {
		t.Fatal("the intent was forgotten: the next try would charge twice")
	}
}

// ---- signature ----

func (r *rig) prompt(t *testing.T, on bool, p eventPayload) map[string]any {
	t.Helper()
	return asMap(t, promptAnswer(r.b, r.clk, r.st, on, p))
}

func TestSignatureQuestionAndTheCashiersAnswer(t *testing.T) {
	for answer, want := range map[string]string{"accept": "", "reject": declineCardDeclined} {
		r := newRig(t)
		r.opts = allOn
		r.during(4, func() {
			m := r.prompt(t, true, eventPayload{Op: "get", AuthorizeRequestID: "evt-1"})
			q, _ := m["prompt"].(map[string]any)
			if q["kind"] != "signature" {
				t.Fatalf("no question: %v", m)
			}
			p := eventPayload{Op: "answer", AuthorizeRequestID: "evt-1", PromptID: q["id"].(string), Answer: answer}
			for i := range 2 {
				if m := r.prompt(t, true, p); m["ok"] != true {
					t.Errorf("%s, time %d: %v", answer, i, m)
				}
			}
		})
		o := r.pay("evt-1", refSig, 500, "GBP")
		if o.approved != (want == "") || o.reason != want {
			t.Errorf("%s: got %+v", answer, o)
		}
	}
}

func TestSignatureIsNeverAnsweredByGuess(t *testing.T) {
	r := newRig(t)
	r.during(4, func() {
		if m := r.prompt(t, false, eventPayload{Op: "get", AuthorizeRequestID: "evt-1"}); m["prompt"] != nil {
			t.Errorf("preview off: %v", m)
		}
		id := r.f.order[0]
		for name, p := range map[string]eventPayload{
			"no word":         {Op: "answer", AuthorizeRequestID: "evt-1", PromptID: id},
			"another word":    {Op: "answer", AuthorizeRequestID: "evt-1", PromptID: id, Answer: "yes"},
			"another prompt":  {Op: "answer", AuthorizeRequestID: "evt-1", PromptID: "ts_other", Answer: "accept"},
			"another payment": {Op: "answer", AuthorizeRequestID: "evt-2", PromptID: id, Answer: "accept"},
		} {
			if m := r.prompt(t, true, p); m["ok"] != false {
				t.Errorf("%s: %v", name, m)
			}
		}
	})
	_ = r.pay("evt-1", refSig, 500, "GBP")
	for _, q := range r.f.reqs {
		if strings.HasSuffix(q, "/signature") {
			t.Fatalf("sent: %s", q)
		}
	}
}

func TestARejectThatCameTooLateIsNotCalledRejected(t *testing.T) {
	r := newRig(t)
	if o := r.pay("evt-1", refSig, 500, "GBP"); o.reason != declineUnknown {
		t.Fatal(o)
	}
	s := r.f.sessions[r.f.order[0]]
	s.Status, s.Script, s.I = "Captured", []string{"Captured"}, 0
	if m := r.prompt(t, true, eventPayload{Op: "answer", AuthorizeRequestID: "evt-1", PromptID: s.ID, Answer: "reject"}); m["error"] != "too_late" {
		t.Fatalf("got %v", m)
	}
}

// ---- receipt ----

func TestReceiptTextAndCardBlockHoldNoCardNumberNameOrExpiry(t *testing.T) {
	r := newRig(t)
	if o := r.pay("off", refOK, 500, "GBP"); o.receipt != "" {
		t.Errorf("preview off: %q", o.receipt)
	}
	r.opts = allOn
	o := r.pay("evt-1", refOK, 500, "GBP")
	if o.receipt != "VISA **** 4242\nContactless\nAUTH AUTH01" {
		t.Errorf("receipt: %q", o.receipt)
	}
	m := asMap(t, receiptAnswer(r.b, true, eventPayload{Op: "read", TransactionRef: o.ref}))
	card, _ := m["card"].(map[string]any)
	if m["ok"] != true || card["scheme"] != "VISA" || card["last4"] != "4242" || card["entry_mode"] != "Contactless" || card["auth_code"] != "AUTH01" || len(card) != 4 {
		t.Errorf("card: %v", m)
	}
	if m := asMap(t, receiptAnswer(r.b, false, eventPayload{TransactionRef: o.ref})); m["error"] != "not_enabled" {
		t.Errorf("off: %v", m)
	}
	if m := asMap(t, receiptAnswer(r.b, true, eventPayload{TransactionRef: "../x"})); m["ok"] != false {
		t.Errorf("bad ref: %v", m)
	}
}

func TestDojosOwnSlipIsUsedWhenItSendsOne(t *testing.T) {
	r := newRig(t)
	r.opts = allOn
	text := func(s string) any {
		return map[string]any{"lineType": "Text", "text": map[string]any{"value": s, "size": "Medium", "align": "Left"}}
	}
	r.f.slip = []any{map[string]any{"lineType": "LogoImage"}, text("SALE\x1b[2J"), map[string]any{"lineType": "SingleLineSeperator"}, text("APPROVED")}
	if o := r.pay("evt-1", refOK, 500, "GBP"); o.receipt != "SALE[2J\n------------------------\nAPPROVED" {
		t.Errorf("got %q", o.receipt)
	}
	long := []any{}
	for range 60 {
		long = append(long, text(strings.Repeat("x", 100)))
	}
	r.f.slip = long
	if o := r.pay("evt-2", refOK, 500, "GBP"); !strings.HasPrefix(o.receipt, "VISA") {
		t.Errorf("a slip that is too long is not cut: %q", o.receipt)
	}
	if got := slipOf(map[string]any{"merchantReceipt": map[string]any{"lines": []any{text("MERCHANT COPY")}}}); got != "" {
		t.Errorf("merchant copy on the customer's receipt: %q", got)
	}
}

// ---- tips, TID ----

func TestTheTipScreenIsAskedForOnlyWhenTheShopWantsIt(t *testing.T) {
	r := newRig(t)
	a := r.pay("a", refOK, 500, "GBP")
	r.opts = allOn
	b := r.pay("b", refOK, 500, "GBP")
	r.opts.machineTips = true
	r.f.tip = 75
	c := r.pay("c", refOK, 500, "GBP")
	if r.f.intents[a.ref].Config != nil || r.f.intents[b.ref].Config != nil {
		t.Error("not asked for")
	}
	pay, _ := r.f.intents[c.ref].Config["payment"].(map[string]any)
	if pay["tipsAllowed"] != true || c.tip != 75 {
		t.Errorf("config %v, answer %+v", r.f.intents[c.ref].Config, c)
	}
}

func TestOptionsAreOffUnlessTheSettingSaysTrue(t *testing.T) {
	for _, v := range []string{"", "false", "1", "TRUE", "yes"} {
		get := func(k string) string { return map[string]string{previewSetting: v, tipsSetting: "true"}[k] }
		if optionsFrom(get) != (options{}) {
			t.Errorf("%q switched something on", v)
		}
	}
	on := optionsFrom(func(k string) string { return map[string]string{previewSetting: "true"}[k] })
	if on != allOn {
		t.Errorf("got %+v", on)
	}
	raw := loadSettings(t)
	if raw[previewSetting] != "false" || raw[tipsSetting] != "false" {
		t.Errorf("manifest defaults: %v", raw)
	}
}

func TestATypedTIDFindsItsMachine(t *testing.T) {
	r := newRig(t)
	if o := r.pay("a", tidOf(termOK), 500, "GBP"); o.reason != declineInvalidReader || len(r.f.reqs) != 0 {
		t.Errorf("preview off: %+v", o)
	}
	r.opts = allOn
	if o := r.pay("b", tidOf(termOK), 500, "GBP"); !o.approved {
		t.Fatalf("got %+v", o)
	}
	if s := r.f.sessions[r.f.order[0]]; s.Term != termOK {
		t.Fatalf("the wrong machine: %s", s.Term)
	}
	if o := r.pay("c", "00000000", 500, "GBP"); o.reason != declineInvalidReader {
		t.Errorf("unknown TID: %+v", o)
	}
	r.f.sameTID = true
	if o := r.pay("d", tidOf(termOK), 500, "GBP"); o.reason != declineInvalidReader {
		t.Errorf("two machines with one TID: never pick one: %+v", o)
	}
	r.f.sameTID = false
	m := asMap(t, readersAnswer(r.b, true, eventPayload{Op: "state", Readers: []string{tidOf(termHang), "00000000", refOK}}))
	rows := m["readers"].([]any)
	if rows[0].(map[string]any)["state"] != "busy" || rows[1].(map[string]any)["state"] != "needs_setup" || rows[2].(map[string]any)["state"] != "ready" {
		t.Errorf("states: %v", rows)
	}
	for _, l := range r.log {
		if strings.Contains(l, tidOf(termOK)) {
			t.Errorf("a TID in the log: %s", l)
		}
	}
	for n, b := range r.st.m {
		if strings.Contains(n+string(b), tidOf(termOK)) {
			t.Errorf("a TID in a record: %s", n)
		}
	}
}

// Only the machine list was asked for: nothing is on a machine, so the sale is
// not locked.
func TestATypedTIDWithoutAnAnswerIsNotAnUnknownPayment(t *testing.T) {
	r := newRig(t)
	r.opts = allOn
	r.b.down = true
	if o := r.pay("a", tidOf(termOK), 500, "GBP"); o.reason != declineNetwork {
		t.Fatalf("got %+v", o)
	}
}
