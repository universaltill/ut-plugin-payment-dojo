package main

// Follow-up of the review of PR 2: a short lag at Dojo, and what a manager's
// decision may change.

import (
	"testing"
	"time"
)

// Within two minutes of the first send a repeat with the same key is not sent:
// Dojo may not show the refund yet.
func TestNoRepeatWithinTwoMinutesOfTheFirstSend(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	r.b.drop = map[string]int{"refund": 1}
	if _, reason := r.refund("rf-1", one(pi, 300, 1000, 0)); reason != declineUnknown {
		t.Fatalf("setup: %q", reason)
	}
	n, start := r.refundPosts(), r.clk.t
	for _, after := range []time.Duration{0, 30 * time.Second, 119 * time.Second} {
		r.clk.t = start.Add(after)
		if _, reason := r.refund("rf-1", one(pi, 300, 1000, 0)); reason != declineUnknown || r.refundPosts() != n {
			t.Fatalf("%s after: got %q, %d sent", after, reason, r.refundPosts()-n)
		}
	}
	r.clk.t = start.Add(2 * time.Minute)
	if _, reason := r.refund("rf-1", one(pi, 300, 1000, 0)); reason != "" || r.refunded(pi) != 300 {
		t.Fatalf("later: %q, %d", reason, r.refunded(pi))
	}
}

func TestTheSameAmountUnderANewIdWaitsAsWell(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	r.b.drop = map[string]int{"refund": 1}
	_, _ = r.refund("rf-1", one(pi, 300, 1000, 0))
	r.clk.t = r.clk.t.Add(100 * time.Second) // past callAlive, within two minutes
	n := r.refundPosts()
	if _, reason := r.refund("rf-2", one(pi, 300, 1000, 0)); reason != declineUnknown || r.refundPosts() != n {
		t.Fatalf("got %q, %d sent", reason, r.refundPosts()-n)
	}
}

func legStates(t *testing.T, r *rig, id string) []string {
	t.Helper()
	rec, found, err := loadRefund(r.st, id)
	if err != nil || !found {
		t.Fatalf("%s: %v %v", id, found, err)
	}
	var out []string
	for _, l := range rec.Legs {
		out = append(out, l.State)
	}
	return out
}

func TestAManagersDecisionIsStoredAsSaid(t *testing.T) {
	for decision, want := range map[string]string{"not_refunded": legVoid, "refunded": legDone} {
		r, pi := lost(t, false)
		p := one(pi, 100, 1000, 0)
		p.ClosedRefunds = []closedRefund{{RefundID: "rf-1", Decision: decision}}
		_, _ = r.refund("rf-2", p)
		if got := legStates(t, r, "rf-1"); len(got) != 1 || got[0] != want {
			t.Errorf("%s: stored %v", decision, got)
		}
	}
}

func TestADecisionNeverChangesAFinishedPart(t *testing.T) {
	for _, decision := range []string{"not_refunded", "refunded"} {
		r := newRig(t)
		p1, p2 := r.sell("s1", 600), r.sell("s2", 400)
		n := 0
		r.b.hook = func(op string) {
			if op == "refund" {
				if n++; n == 2 {
					r.b.drop = map[string]int{"refund": 1}
				}
			}
		}
		if _, reason := r.refund("rf-1", split(p1, p2, 500, 300)); reason != declineRefundPart {
			t.Fatalf("setup: %q", reason)
		}
		r.b.hook = nil
		p := one(p1, 50, 600, 500)
		p.ClosedRefunds = []closedRefund{{RefundID: "rf-1", Decision: decision}}
		_, _ = r.refund("rf-2", p)
		want := map[string]string{"not_refunded": legVoid, "refunded": legDone}[decision]
		if got := legStates(t, r, "rf-1"); len(got) != 2 || got[0] != legDone || got[1] != want {
			t.Errorf("%s: stored %v", decision, got)
		}
	}
}
