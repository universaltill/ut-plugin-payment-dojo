package main

import (
	"testing"
	"time"
)

// A refund the till closed and a new refund of the same sale (ut-docs
// payment-provider-contract.md, closed_refunds): "not refunded" is asked at Dojo
// on every call that carries it, and the new refund is sent only when Dojo shows
// that the old one was not made. The new one is never answered from the old one.

func closed(p eventPayload, id, decision string) eventPayload {
	p.ClosedRefunds = append(p.ClosedRefunds, closedRefund{RefundID: id, Decision: decision})
	return p
}

// Refund rf-1 (300) got no answer. Dojo shows only one total per payment.
func TestANewRefundAfterAClosedOne(t *testing.T) {
	for _, c := range []struct {
		name     string
		made     bool
		decision string
		amount   int64
		booked   []int64 // empty: the till does not say
		want     string
		paid     int64
	}{
		{"made, not refunded, same amount, booked absent", true, "not_refunded", 300, nil, declineNotSent, 300},
		{"made, not refunded, larger, booked absent", true, "not_refunded", 400, nil, declineNotSent, 300},
		{"made, not refunded, larger, booked 0", true, "not_refunded", 400, []int64{0}, declineNotSent, 300},
		{"made, not refunded, same amount, booked 0", true, "not_refunded", 300, []int64{0}, declineNotSent, 300},
		{"made, not refunded, smaller, booked 0", true, "not_refunded", 100, []int64{0}, declineNotSent, 300},
		{"made, not refunded, all that is left", true, "not_refunded", 700, []int64{0}, declineNotSent, 300},
		{"made, not refunded, more than is left", true, "not_refunded", 900, []int64{0}, declineNotSent, 300},
		{"not made, not refunded, same amount", false, "not_refunded", 300, []int64{0}, "", 300},
		{"not made, not refunded, another amount, booked absent", false, "not_refunded", 400, nil, "", 400},
		{"made, refunded, same amount", true, "refunded", 300, []int64{300}, "", 600},
		{"made, refunded, booked absent", true, "refunded", 300, nil, "", 600},
		{"made, no decision, same amount", true, "", 300, []int64{0}, declineNotSent, 300},
		{"made, no decision, larger", true, "", 400, []int64{0}, declineNotSent, 300},
		{"made, no decision, more than is left", true, "", 900, []int64{0}, declineNotSent, 300},
		{"made, no decision, booked absent", true, "", 400, nil, declineNotSent, 300},
		{"made, no decision, but booked", true, "", 300, []int64{300}, "", 600},
	} {
		r, pi := lost(t, c.made)
		n := r.refundPosts()
		for i, id := range []string{"rf-2", "rf-3"} {
			p := one(pi, c.amount, 1000, c.booked...)
			if c.decision != "" {
				p = closed(p, "rf-1", c.decision)
			}
			if _, reason := r.refund(id, p); reason != c.want || r.refunded(pi) != c.paid || c.want != "" && r.refundPosts() != n {
				t.Errorf("%s, try %d: told %q with %d paid, want %q with %d", c.name, i+1, reason, r.refunded(pi), c.want, c.paid)
			}
			if c.want == "" {
				break
			}
		}
	}
}

func TestNotRefundedNeedsAnAnswerOfDojo(t *testing.T) {
	r, pi := lost(t, false)
	p := closed(one(pi, 400, 1000, 0), "rf-1", "not_refunded")
	r.f.denyAll = 500
	if _, reason := r.refund("rf-2", p); reason != declineNotSent {
		t.Errorf("Dojo cannot be read: %q", reason)
	}
	r.f.denyAll = 0
	if _, reason := r.refund("rf-3", p); reason != "" || r.refunded(pi) != 400 {
		t.Errorf("readable again: %q, %d", reason, r.refunded(pi))
	}
}

// Two minutes: the request may still arrive, and Dojo may not show it yet.
func TestNotRefundedTooEarlyIsNotSent(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	r.b.drop = map[string]int{"refund": 1}
	_, _ = r.refund("rf-1", one(pi, 300, 1000, 0))
	start := r.clk.t
	p := closed(one(pi, 400, 1000, 0), "rf-1", "not_refunded")
	for after, want := range map[time.Duration]string{0: declineNotSent, 119 * time.Second: declineNotSent} {
		r.clk.t = start.Add(after)
		if _, reason := r.refund("rf-2", p); reason != want {
			t.Errorf("%s after: %q", after, reason)
		}
	}
	r.clk.t = start.Add(2 * time.Minute)
	if _, reason := r.refund("rf-2", p); reason != "" || r.refunded(pi) != 400 {
		t.Errorf("later: %q, %d", reason, r.refunded(pi))
	}
}

// The decision was right; the till repeats it for 90 days.
func TestARightDecisionDoesNotBlockLaterRefunds(t *testing.T) {
	for _, tell := range []bool{true, false} {
		r, pi := lost(t, false)
		booked := int64(0)
		for _, id := range []string{"rf-2", "rf-3", "rf-4"} {
			p := one(pi, 200, 1000)
			if tell {
				p = one(pi, 200, 1000, booked)
			}
			if _, reason := r.refund(id, closed(p, "rf-1", "not_refunded")); reason != "" {
				t.Errorf("told %v, %s: %q", tell, id, reason)
			}
			booked += 200
			r.later()
		}
		if r.refunded(pi) != 600 {
			t.Errorf("told %v: %d", tell, r.refunded(pi))
		}
	}
}

// Without a record (the plugin was installed again) the money alone decides.
func TestNotRefundedWithoutARecord(t *testing.T) {
	for _, c := range []struct {
		shown  int64
		booked []int64
		want   string
	}{{300, nil, declineNotSent}, {300, []int64{0}, declineNotSent}, {300, []int64{299}, declineNotSent}, {300, []int64{300}, ""}, {0, nil, ""}} {
		r := newRig(t)
		pi := r.sell("s1", 1000)
		r.f.intents[pi].Refunded = c.shown
		if _, reason := r.refund("rf-2", closed(one(pi, 400, 1000, c.booked...), "rf-1", "not_refunded")); reason != c.want {
			t.Errorf("%+v: %q", c, reason)
		}
	}
}

// The closed refund went to another payment of the sale, or half of it did.
func TestNotRefundedOnAnotherPaymentOfTheSale(t *testing.T) {
	r, p1 := lost(t, true)
	p2 := r.sell("s2", 400)
	if _, reason := r.refund("rf-2", closed(one(p2, 100, 400, 0), "rf-1", "not_refunded")); reason != declineNotSent || r.refunded(p2) != 0 {
		t.Errorf("another payment: %q, %d", reason, r.refunded(p2))
	}
	if _, reason := r.refund("rf-3", closed(split(p2, p1, 100, 100), "rf-1", "not_refunded")); reason != declineNotSent || r.refunded(p2) != 0 {
		t.Errorf("a split refund: %q, %d", reason, r.refunded(p2))
	}

	r = newRig(t)
	p1, p2 = r.sell("s1", 600), r.sell("s2", 400)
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
	r.later()
	for _, p := range []eventPayload{one(p1, 50, 600, 0), one(p2, 50, 400, 0), one(p1, 50, 600)} {
		if _, reason := r.refund("rf-2", closed(p, "rf-1", "not_refunded")); reason != declineNotSent {
			t.Errorf("the first half was made: %q", reason)
		}
	}
	if _, reason := r.refund("rf-3", closed(one(p1, 50, 600, 500), "rf-1", "not_refunded")); reason != "" {
		t.Errorf("the till has booked that half: %q", reason)
	}
}

// A repeat of the same id is answered from its own record, and an id that may
// have been sent is never told "not sent".
func TestARepeatBesideAClosedRefund(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	if _, reason := r.refund("rf-2", one(pi, 200, 1000, 0)); reason != "" {
		t.Fatal(reason)
	}
	r.f.intents[pi].Refunded += 300
	if _, reason := r.refund("rf-2", closed(one(pi, 200, 1000, 0), "rf-1", "not_refunded")); reason != "" {
		t.Errorf("done: %q", reason)
	}
	r, pi = lost(t, false)
	r.f.intents[pi].Refunded += 200
	if _, reason := r.refund("rf-1", closed(one(pi, 300, 1000, 0), "rf-0", "not_refunded")); reason != declineUnknown {
		t.Errorf("open: %q", reason)
	}
}

func TestBothDecisionsAboutOneRefund(t *testing.T) {
	for _, order := range [][]string{{"refunded", "not_refunded"}, {"not_refunded", "refunded"}} {
		r, pi := lost(t, true)
		p := one(pi, 400, 1000)
		for _, d := range order {
			p = closed(p, "rf-1", d)
		}
		if _, reason := r.refund("rf-2", p); reason != declineNotSent {
			t.Errorf("%v: %q", order, reason)
		}
	}
}

// The till cannot say what it booked: money from before the old refund is not
// the old refund's.
func TestMoneyFromBeforeTheClosedRefundIsNotItsMoney(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	r.f.intents[pi].Refunded = 200
	r.b.drop = map[string]int{"refund": 1}
	_, _ = r.refund("rf-1", one(pi, 300, 1000))
	r.later()
	if _, reason := r.refund("rf-2", closed(one(pi, 400, 1000), "rf-1", "not_refunded")); reason != "" || r.refunded(pi) != 600 {
		t.Errorf("got %q, %d", reason, r.refunded(pi))
	}
}

// A decision about the refund itself does not answer it.
func TestADecisionAboutTheRefundItselfIsNoAnswer(t *testing.T) {
	for _, d := range []string{"refunded", "not_refunded"} {
		r, pi := lost(t, true)
		n := r.refundPosts()
		if _, reason := r.refund("rf-1", closed(one(pi, 300, 1000, 0), "rf-1", d)); reason != declineUnknown || r.refundPosts() != n {
			t.Errorf("%s: %q", d, reason)
		}
	}
}

// The new refund's own finished part, and one the till never heard of, explain
// their money; only the rest is the closed refund's.
func TestOurOwnFinishedRefundsExplainTheirMoney(t *testing.T) {
	r, pi := lost(t, false)
	if _, reason := r.refund("rf-2", closed(one(pi, 200, 1000, 0), "rf-1", "not_refunded")); reason != "" {
		t.Fatal(reason)
	}
	r.later()
	if _, reason := r.refund("rf-3", closed(one(pi, 500, 1000, 0), "rf-1", "not_refunded")); reason != "" || r.refunded(pi) != 700 {
		t.Errorf("rf-2 is made and the till was not told: %q, %d", reason, r.refunded(pi))
	}
	r.f.intents[pi].Refunded += 100
	r.later()
	if _, reason := r.refund("rf-4", closed(one(pi, 150, 1000, 700), "rf-1", "not_refunded")); reason != declineNotSent {
		t.Errorf("100 more than all of ours: %q", reason)
	}
}

// Dojo's schema allows refundedAmount to be null. That is no proof that nothing
// went back.
func TestNoRefundedAmountIsNoProof(t *testing.T) {
	for _, made := range []bool{true, false} {
		r, pi := lost(t, made)
		r.f.nullRefunded = true
		n := r.refundPosts()
		if _, reason := r.refund("rf-2", closed(one(pi, 400, 1000, 0), "rf-1", "not_refunded")); reason != declineNotSent {
			t.Errorf("made %v, not refunded: %q", made, reason)
		}
		if _, reason := r.refund("rf-3", one(pi, 300, 1000, 0)); reason != declineNotSent {
			t.Errorf("made %v, the same amount: %q", made, reason)
		}
		if _, reason := r.refund("rf-1", one(pi, 300, 1000, 0)); reason != declineUnknown {
			t.Errorf("made %v, its own repeat: %q", made, reason)
		}
		if r.refundPosts() != n {
			t.Errorf("made %v: %d more sent", made, r.refundPosts()-n)
		}
	}
	r := newRig(t) // a first refund needs no such proof
	pi := r.sell("s1", 1000)
	r.f.nullRefunded = true
	if _, reason := r.refund("rf-1", one(pi, 300, 1000, 0)); reason != "" {
		t.Errorf("a first refund: %q", reason)
	}
}

// The closed refund went to a payment that cannot be read now, and the new one
// goes to another that can.
func TestNotRefundedOnAPaymentThatCannotBeRead(t *testing.T) {
	r, p1 := lost(t, false)
	p2 := r.sell("s2", 400)
	_ = p1
	r.b.hook = func(op string) {
		r.f.denyAll = 500
		r.b.hook = func(string) { r.f.denyAll = 0 }
	}
	if _, reason := r.refund("rf-2", closed(one(p2, 100, 400, 0), "rf-1", "not_refunded")); reason != declineNotSent || r.refunded(p2) != 0 {
		t.Errorf("%q, %d", reason, r.refunded(p2))
	}
}

// A refund that Dojo refused explains no money.
func TestARefusedRefundExplainsNoMoney(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	r.f.refundStatus = 400
	if _, reason := r.refund("rf-0", one(pi, 300, 1000, 0)); reason != declineRefundDenied {
		t.Fatal(reason)
	}
	r.f.refundStatus = 0
	r.b.lose, r.b.loseN = "refund", 1
	_, _ = r.refund("rf-1", one(pi, 300, 1000, 0))
	r.later()
	if _, reason := r.refund("rf-2", closed(one(pi, 100, 1000), "rf-1", "not_refunded")); reason != declineNotSent {
		t.Errorf("%q", reason)
	}
}
