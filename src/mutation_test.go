package main

// Scenarios that a mutation run of 2026-12-24 showed to be unguarded: each test
// here fails when one check on a money path is taken out.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// neverArrived leaves a sale of 500 whose session request may still be on its
// way: the intent exists and lists no session.
func neverArrived(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.b.drop = map[string]int{opSessionCreate: 2}
	if o := r.pay("evt-1", refOK, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("setup: %+v", o)
	}
	return r
}

func TestARefusalAfterALostSessionRequestStaysUnknown(t *testing.T) {
	r := neverArrived(t)
	if o := r.pay("evt-1", "", 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("got %+v", o)
	}
}

// The basket changed and the cancel of the old intent is not confirmed: the
// customer must never be asked for the old amount.
func TestAnotherAmountNeverGoesOnTheOldIntent(t *testing.T) {
	r := neverArrived(t)
	r.b.drop = map[string]int{opIntentCancel: 1}
	if o := r.pay("evt-1", refOK, 400, "GBP"); o.approved || o.reason != declineUnknown {
		t.Errorf("got %+v", o)
	}
	if n := r.count("POST /terminal-sessions"); n != 0 {
		t.Errorf("a machine asks for 500 on a sale of 400 (%d sessions)", n)
	}
	// The next tap cancels it for good and takes the new amount.
	if o := r.pay("evt-1", refOK, 400, "GBP"); !o.approved || r.f.intents[o.ref].Amount != 400 {
		t.Errorf("next tap: %+v", o)
	}
}

func TestCancelIsNotProvenWhileALostSessionRequestIsOpen(t *testing.T) {
	r := neverArrived(t)
	markCancel(r.st, r.clk, "evt-1")
	r.b.drop = map[string]int{opIntentCancel: 1}
	if o := r.pay("evt-1", refOK, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("got %+v", o)
	}
}

// The first request was lost, the repeat is refused: 409 can be our own session.
func TestARefusedRepeatOfTheSessionRequestIsUnknown(t *testing.T) {
	r := newRig(t)
	r.b.drop = map[string]int{opSessionCreate: 1}
	if o := r.pay("evt-1", refBusy, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("got %+v", o)
	}
}

func TestStorageThatBreaksAfterTheIntentStopsTheSession(t *testing.T) {
	r := newRig(t)
	r.b.after = func(op string) {
		if op == opIntentCreate {
			r.breakStorage("refuse")
		}
	}
	if o := r.pay("evt-1", refOK, 500, "GBP"); o.reason != declineStorage || r.count("POST /terminal-sessions") != 0 {
		t.Fatalf("got %+v", o)
	}
}

func TestADeclinedIntentThatDisappearedStopsTheNextTry(t *testing.T) {
	r := newRig(t)
	if o := r.pay("evt-1", refDec, 500, "GBP"); o.reason != declineCardDeclined {
		t.Fatalf("setup: %+v", o)
	}
	r.f.intents = map[string]*fIntent{}
	if o := r.pay("evt-1", refOK, 500, "GBP"); o.approved || o.reason != declineUnknown {
		t.Fatalf("got %+v", o)
	}
}

func TestSessionWordsOnASale(t *testing.T) {
	r := newRig(t)
	r.f.nextScript = []string{"Initiated", "Authorized", "Captured"}
	if o := r.pay("a", refOK, 500, "GBP"); !o.approved {
		t.Errorf("authorised, then captured: %+v", o)
	}
	r.f.nextScript = []string{"Initiated", "Canceled"}
	if o := r.pay("b", refOK, 500, "GBP"); o.reason != declineCancelled {
		t.Errorf("cancelled on the machine: %+v", o)
	}
	r.f.nextScript = []string{"SignatureVerificationRejected"}
	r.b.hook = func(op string) {
		if op == opSessionGet {
			for _, in := range r.f.intents {
				in.Status = "Captured"
			}
		}
	}
	if o := r.pay("c", refOK, 500, "GBP"); o.reason != declineUnknown {
		t.Errorf("signature refused, but the money was taken: %+v", o)
	}
}

// ---- refunds ----

func (r *rig) refundPosts() (n int) {
	for _, q := range r.f.reqs {
		if strings.HasPrefix(q, "POST ") && strings.HasSuffix(q, "/refunds") {
			n++
		}
	}
	return n
}

// lost leaves refund rf-1 of 300 on a payment of 1000 without an answer.
func lost(t *testing.T, arrived bool) (*rig, string) {
	t.Helper()
	r := newRig(t)
	pi := r.sell("s1", 1000)
	if arrived {
		r.b.lose, r.b.loseN = "refund", 1
	} else {
		r.b.drop = map[string]int{"refund": 1}
	}
	if _, reason := r.refund("rf-1", one(pi, 300, 1000, 0)); reason != declineUnknown {
		t.Fatalf("setup: %q", reason)
	}
	r.later()
	return r, pi
}

func TestARefusedRepeatOfARefundStaysOpenForEver(t *testing.T) {
	r, pi := lost(t, false)
	r.f.refundStatus = 400
	for i := range 3 {
		if _, reason := r.refund("rf-1", one(pi, 300, 1000, 0)); reason != declineUnknown {
			t.Fatalf("time %d: %q", i, reason)
		}
	}
}

func TestARefusedHeirIsUnknown(t *testing.T) {
	r, pi := lost(t, false)
	r.f.refundStatus = 400
	if _, reason := r.refund("rf-2", one(pi, 300, 1000, 0)); reason != declineUnknown {
		t.Fatalf("rf-1 may still arrive with this key: %q", reason)
	}
}

// rf-2 took over the key of rf-1 and was stopped before it sent it.
func TestAnHeirThatWasStoppedStillBlocksOtherAmounts(t *testing.T) {
	r, pi := lost(t, false)
	n := 0
	r.b.hook = func(op string) {
		if op == opIntentGet {
			if n++; n == 2 {
				r.b.drop = map[string]int{opIntentGet: 1}
			}
		}
	}
	if _, reason := r.refund("rf-2", one(pi, 300, 1000, 0)); reason != declineUnknown || r.refunded(pi) != 0 {
		t.Fatalf("setup: %q", reason)
	}
	r.b.hook = nil
	r.later()
	if _, reason := r.refund("rf-3", one(pi, 200, 1000, 0)); reason != declineNotSent || r.refunded(pi) != 0 {
		t.Fatalf("got %q, %d", reason, r.refunded(pi))
	}
}

func TestARefundThatALaterOneTookOverIsNotSentAgain(t *testing.T) {
	r, pi := lost(t, false)
	if _, reason := r.refund("rf-2", one(pi, 300, 1000, 0)); reason != "" || r.refunded(pi) != 300 {
		t.Fatal(reason)
	}
	n := r.refundPosts()
	if _, reason := r.refund("rf-1", one(pi, 300, 1000, 300)); reason != declineUnknown || r.refundPosts() != n {
		t.Fatalf("got %q, %d requests", reason, r.refundPosts()-n)
	}
}

func TestTheOldRecordMustCloseBeforeItsKeyIsUsed(t *testing.T) {
	r, pi := lost(t, false)
	r.st.refusePut = func(name, _ string) bool { return name == refundName("rf-1") }
	if _, reason := r.refund("rf-2", one(pi, 300, 1000, 0)); reason != declineUnknown || r.refunded(pi) != 0 {
		t.Fatalf("got %q, %d", reason, r.refunded(pi))
	}
}

func TestEachRefundRecordIsWrittenBeforeTheNextStep(t *testing.T) {
	for _, state := range []string{legPrepared, legSent} {
		r := newRig(t)
		pi := r.sell("s1", 1000)
		r.st.refusePut = func(_, data string) bool { return strings.Contains(data, `"s":"`+state+`"`) }
		if _, reason := r.refund("rf", one(pi, 300, 1000)); reason != declineNotSent || r.refunded(pi) != 0 {
			t.Errorf("%s: got %q, %d", state, reason, r.refunded(pi))
		}
	}
}

// Leg 1 is unknown; that leg 2 cannot be refunded says nothing about it.
func TestARefusedSecondLegDoesNotHideAnUnknownFirst(t *testing.T) {
	r := newRig(t)
	p1, p2 := r.sell("s1", 600), r.sell("s2", 400)
	r.b.drop = map[string]int{"refund": 1}
	if _, reason := r.refund("rf", split(p1, p2, 500, 300)); reason != declineUnknown {
		t.Fatalf("setup: %q", reason)
	}
	r.f.intents[p2].Status = "Reversed"
	if _, reason := r.refund("rf", split(p1, p2, 500, 300)); reason != declineUnknown {
		t.Fatalf("got %q", reason)
	}
}

func TestOnlyATakenPaymentIsRefunded(t *testing.T) {
	for _, status := range []string{"Created", "Authorized", "Reversed", "Refunded", "Settling"} {
		r := newRig(t)
		pi := r.sell("s1", 1000)
		r.f.intents[pi].Status = status
		if _, reason := r.refund("rf", one(pi, 300, 1000)); reason != declineRefundDenied || r.refundPosts() != 0 {
			t.Errorf("%s: got %q, %d requests", status, reason, r.refundPosts())
		}
	}
}

// The till booked the lost refund by hand: its money is explained once, not twice.
func TestABookedRefundIsNotCountedTwice(t *testing.T) {
	r, pi := lost(t, true)
	if _, reason := r.refund("rf-2", one(pi, 300, 1000, 300)); reason != "" || r.refunded(pi) != 600 {
		t.Fatalf("setup: %q, %d", reason, r.refunded(pi))
	}
	r.later()
	r.f.intents[pi].Refunded += 100 // in Dojo's portal
	if _, reason := r.refund("rf-3", one(pi, 100, 1000, 600)); reason != declineNotSent {
		t.Fatalf("got %q, %d", reason, r.refunded(pi))
	}
}

// Dojo shows less money back than before the refund: not the payment we know.
func TestARepeatStopsWhenLessShowsThanBefore(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	if _, reason := r.refund("rf-0", one(pi, 300, 1000)); reason != "" {
		t.Fatal(reason)
	}
	r.b.drop = map[string]int{"refund": 1}
	_, _ = r.refund("rf-1", one(pi, 200, 1000))
	r.clk.t = r.clk.t.Add(time.Minute)
	r.f.intents[pi].Refunded = 0
	n := r.refundPosts()
	if _, reason := r.refund("rf-1", one(pi, 200, 1000)); reason != declineUnknown || r.refundPosts() != n {
		t.Fatalf("got %q", reason)
	}
}

// ---- holds and refunds on the machine ----

// Dojo holds 5000, the till knows of 3000: 4000 is the till's own mistake.
func TestACaptureAboveWhatTheTillHeldIsRefused(t *testing.T) {
	r, ref := heldRig(t)
	if m := r.capture(t, holdEv("capture:h1:1", ref, 4000, 3000)); m["error"] != "invalid_request" || len(r.f.intents[ref].Captures) != 0 {
		t.Fatalf("got %v", m)
	}
}

func TestACardRefundRepeatedWithAnotherAmountIsUnknown(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	r.opts = allOn
	r.b.allowUndeclared()
	r.f.nextScript = []string{"Expired"}
	if _, why := r.cardRefund("c1", pi, 500); why != declineUnknown {
		t.Fatalf("setup: %q", why)
	}
	s := r.f.sessions[r.f.order[1]]
	s.Script, s.I = []string{"Captured"}, 0
	if _, why := r.cardRefund("c1", pi, 400); why != declineUnknown {
		t.Fatalf("500 went back, not 400: %q", why)
	}
}

// ---- what the cloud answers and what the till may believe (ut-docs PR 8775) ----

// binding_mismatch: the cloud's own refund check, before Dojo is asked.
func TestTheCloudsRefundCheckMeansNotSent(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	r.b.bindRefund(100, pi)
	if _, reason := refundMain(r.b, r.clk, r.st, refundEv("rf-1", one(pi, 300, 1000))); reason != declineNotSent || r.refundPosts() != 0 {
		t.Fatalf("got %q", reason)
	}
	// On a repeat it says nothing about the first call.
	r, pi = lost(t, true)
	r.b.bindRefund(100, pi)
	if _, reason := refundMain(r.b, r.clk, r.st, refundEv("rf-1", one(pi, 300, 1000, 0))); reason != declineUnknown {
		t.Fatalf("repeat: %q", reason)
	}
}

// The only kind of terminal session this plugin can start is a sale on a
// payment intent. A refund always names the original payment.
func TestTheOnlySessionThatChargesOrPaysNamesAPayment(t *testing.T) {
	src, err := filepath.Glob("*.go")
	if err != nil || len(src) == 0 {
		t.Fatal(err)
	}
	for _, f := range src {
		b, _ := os.ReadFile(f)
		if !strings.HasSuffix(f, "_test.go") && strings.Contains(strings.ToLower(string(b)), `"unlinkedrefund"`) {
			t.Errorf("%s can build a refund to any card", f)
		}
	}
	env, bad := toRelay(opSessionCreate, map[string]any{"terminal_id": refOK, "intent_id": "pi_1", "sessionType": "x", "amount_minor": 5.0})
	got, _ := json.Marshal(env.Body)
	if want := `{"details":{"sale":{"paymentIntentId":"pi_1"},"sessionType":"Sale"},"terminalId":"` + termOK + `"}`; bad != "" || string(got) != want {
		t.Errorf("got %s", got)
	}
}

// not_charged only when Dojo itself shows that no try of this sale took money.
func TestNotChargedNeedsDojosWordOnEveryTry(t *testing.T) {
	r := newRig(t)
	for i, script := range []string{"Declined", "Canceled"} { // two tries on one intent
		r.f.nextScript = []string{"Initiated", script}
		if o := r.pay("a", refOK, 500, "GBP"); o.approved || !o.notCharged {
			t.Errorf("try %d: %+v", i, o)
		}
	}
	for name, change := range map[string]func(*rig){
		"the intent cannot be read": func(r *rig) { r.b.drop = map[string]int{opIntentGet: 9} },
		"the intent holds money":    func(r *rig) { onDecline(r, func(in *fIntent) { in.Status = "Captured" }) },
		"a capture is listed":       func(r *rig) { onDecline(r, func(in *fIntent) { in.Captures = []fCapture{{500, "Successful"}} }) },
		"a session we do not know": func(r *rig) {
			onDecline(r, func(in *fIntent) {
				r.f.sessions["ts_x"] = &fSession{ID: "ts_x", Status: "Initiated"}
				in.Sessions = append(in.Sessions, "ts_x")
			})
		},
		"our session is not on it": func(r *rig) { onDecline(r, func(in *fIntent) { in.Sessions = nil }) },
	} {
		r := newRig(t)
		r.f.nextScript = []string{"Initiated", "Declined"}
		change(r)
		if o := r.pay("a", refOK, 500, "GBP"); o.approved || o.notCharged {
			t.Errorf("%s: %+v", name, o)
		}
	}
	// An earlier intent of the same sale is out of sight.
	r = newRig(t)
	_ = r.pay("a", refDec, 500, "GBP")
	if o := r.pay("a", refDec, 400, "GBP"); o.reason != declineCardDeclined || o.notCharged {
		t.Errorf("second intent: %+v", o)
	}
	// Unknown, busy and refusals before anything was sent never say it.
	for _, m := range []string{refExp, refBusy, refOff, ""} {
		if o := newRig(t).pay("a", m, 500, "GBP"); o.notCharged {
			t.Errorf("%s: %+v", m, o)
		}
	}
}

// onDecline changes the intent once the declined session has been read.
func onDecline(r *rig, f func(*fIntent)) {
	r.b.after = func(op string) {
		if op != opSessionGet {
			return
		}
		for _, s := range r.f.sessions {
			if s.Status == "Declined" || s.Status == "Canceled" {
				f(r.f.intents[s.Intent])
			}
		}
	}
}

// Another capture shows on the hold (Dojo's portal), not the one whose answer was lost.
func TestSomebodyElsesCaptureIsNotOurs(t *testing.T) {
	for name, other := range map[string][]fCapture{
		"another amount": {{200, "Successful"}},
		"not finished":   {{1000, "Successful"}, {500, "Created"}},
	} {
		r, ref := heldRig(t)
		r.b.drop = map[string]int{opCapture: 1}
		ev := holdEv("capture:h1:1", ref, 1000, 5000)
		_ = r.capture(t, ev)
		in := r.f.intents[ref]
		in.Status, in.Captures = "Captured", other
		if m := r.capture(t, ev); m["error"] != declineUnknown {
			t.Errorf("%s: %v", name, m)
		}
	}
}

// Dojo still says Authorized but lists a capture: neither a second capture nor a release.
func TestAHoldWithACaptureOnItIsLeftAlone(t *testing.T) {
	for _, c := range []fCapture{{200, "Successful"}, {200, "Created"}} {
		r, ref := heldRig(t)
		r.f.intents[ref].Captures = []fCapture{c}
		if m := r.capture(t, holdEv("capture:h1:1", ref, 1000, 5000)); m["error"] != declineUnknown {
			t.Errorf("%s, capture: %v", c.Status, m)
		}
		if m := r.release(t, holdEv("release:h1:1", ref, 0, 5000)); m["error"] != declineUnknown {
			t.Errorf("%s, release: %v", c.Status, m)
		}
		if in := r.f.intents[ref]; in.Status != "Authorized" || len(in.Captures) != 1 {
			t.Errorf("%s: touched: %+v", c.Status, in)
		}
	}
}
