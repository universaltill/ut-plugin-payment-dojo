package main

// Outcomes nobody can vouch for (ut-docs#8575): the faults found on 2026-12-24
// in the sibling card plugins, written as tests against the fake Dojo.

import (
	"strings"
	"testing"
	"time"
)

// A refusal of the REPEAT (no reader, other currency, no amount) says nothing
// about the first call, whose payment may be on the machine.
func TestARefusalOnARetryNeverFreesASaleOfUnknownOutcome(t *testing.T) {
	for name, again := range map[string]struct {
		reader, cur string
		amount      int64
	}{
		"no reader":  {"", "GBP", 500},
		"bad reader": {"rd_x", "GBP", 500},
		"currency":   {refExp, "EUR", 500},
		"amount":     {refExp, "GBP", 0},
	} {
		r := newRig(t)
		if o := r.pay("evt-1", refExp, 500, "GBP"); o.reason != declineUnknown {
			t.Fatalf("setup: %+v", o)
		}
		if o := r.pay("evt-1", again.reader, again.amount, again.cur); o.approved || o.reason != declineUnknown {
			t.Errorf("%s: the first payment is still unknown, got %+v", name, o)
		}
		if r.count("POST /terminal-sessions") != 1 {
			t.Errorf("%s: a second session was started", name)
		}
	}
}

// Pay again after an unknown answer reports how the FIRST payment ended; it
// never puts a new payment on the machine by itself. Only the call after that is a new try.
func TestPayAgainAfterUnknownReportsTheEndAndStartsNothing(t *testing.T) {
	r := newRig(t)
	if o := r.pay("evt-1", refSig, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("setup: %+v", o)
	}
	s := r.f.sessions[r.f.order[0]]
	s.Script, s.I = []string{"Declined"}, 0
	if o := r.pay("evt-1", refSig, 500, "GBP"); o.approved || o.reason != declineCardDeclined {
		t.Fatalf("the first payment was declined: that is the answer, got %+v", o)
	}
	if n := r.count("POST /terminal-sessions"); n != 1 {
		t.Fatalf("nothing new on the machine, got %d sessions", n)
	}
	r.f.nextScript = []string{"Captured"}
	if o := r.pay("evt-1", refSig, 500, "GBP"); !o.approved || r.count("POST /terminal-sessions") != 2 {
		t.Fatalf("the cashier was told; the next tap is a new try, got %+v", o)
	}
}

// Without a record that reads back nothing is sent: the next tap could not find
// the payment and would charge the customer again.
func TestNothingIsSentWithoutARecordThatReadsBack(t *testing.T) {
	for _, mode := range []string{"refuse", "drop"} {
		r := newRig(t)
		r.breakStorage(mode)
		o := r.pay("evt-1", refOK, 500, "GBP")
		if o.approved {
			t.Fatalf("%s: approved without a record: %+v", mode, o)
		}
		if n := r.count("POST /terminal-sessions"); n != 0 {
			t.Fatalf("%s: %d sessions sent without a record", mode, n)
		}
	}
}

// A broken read hides an earlier payment: that is not a refusal.
func TestAnUnreadableRecordIsUnknownAndSendsNothing(t *testing.T) {
	r := newRig(t)
	if o := r.pay("evt-1", refExp, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("setup: %+v", o)
	}
	r.breakStorage("read")
	n := len(r.f.reqs)
	if o := r.pay("evt-1", refExp, 500, "GBP"); o.approved || o.reason != declineUnknown {
		t.Fatalf("got %+v", o)
	}
	if len(r.f.reqs) != n {
		t.Fatalf("nothing may be sent, got %v", r.f.reqs[n:])
	}
}

// Dojo answers 404 for a cancelled intent (docs: retrieve needs
// returnCanceled=true). After the plugin itself cancelled it the sale must go on.
func TestAnIntentWeCancelledIsNotFoundAndTheNextTryGoesOn(t *testing.T) {
	r := newRig(t)
	if o := r.pay("evt-1", refDec, 500, "GBP"); o.reason != declineCardDeclined {
		t.Fatalf("setup: %+v", o)
	}
	r.b.lose, r.b.loseN = "intent_cancel", 1
	if o := r.pay("evt-1", refOK, 400, "GBP"); !o.approved {
		t.Fatalf("the 500 intent was cancelled by us, 400 is a new one: %+v", o)
	}
}

// A 404 on an intent we did NOT cancel is no proof: the shop may have connected
// another Dojo account meanwhile.
func TestAnIntentThatDisappearedIsUnknown(t *testing.T) {
	r := newRig(t)
	if o := r.pay("evt-1", refExp, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("setup: %+v", o)
	}
	r.f.intents, r.f.sessions = map[string]*fIntent{}, map[string]*fSession{}
	for range 2 {
		if o := r.pay("evt-1", refOK, 500, "GBP"); o.approved || o.reason != declineUnknown {
			t.Fatalf("got %+v", o)
		}
	}
	if r.count("POST /terminal-sessions") != 1 {
		t.Fatal("no second session")
	}
}

// Two payments at once: neither may lose its record.
func TestTwoSalesAtOnceKeepBothRecords(t *testing.T) {
	r := newRig(t)
	r.b.hook = func(op string) {
		if op != "session_create" {
			return
		}
		r.b.hook = nil
		if o := r.pay("evt-2", refExp, 700, "GBP"); o.reason != declineUnknown {
			t.Fatalf("inner sale: %+v", o)
		}
		r.b.bindAuthorize(500, "GBP")
		r.clk.t = t0
	}
	if o := r.pay("evt-1", refExp, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("outer sale: %+v", o)
	}
	r.clk.t = t0.Add(time.Minute)
	for ev, amt := range map[string]int64{"evt-1": 500, "evt-2": 700} {
		if o := r.pay(ev, refExp, amt, "GBP"); o.reason != declineUnknown {
			t.Fatalf("%s: %+v", ev, o)
		}
	}
	if n := r.count("POST /terminal-sessions"); n != 2 {
		t.Fatalf("one session per sale, got %d: a record was lost", n)
	}
}

func TestDeclineCodesAreTheTillsOwnWords(t *testing.T) {
	r := newRig(t)
	if o := r.pay("a", refBusy, 500, "GBP"); o.reason != "reader_busy" {
		t.Errorf("busy: %+v", o)
	}
	r.f.denyAll = 401
	if o := r.pay("b", refOK, 500, "GBP"); o.reason != "auth_failed" {
		t.Errorf("bad key: %+v", o)
	}
	for _, l := range r.log {
		if strings.Contains(l, "terminal_busy") || strings.Contains(l, "dojo_auth") {
			t.Errorf("old word: %s", l)
		}
	}
}
