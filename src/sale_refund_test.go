package main

import (
	"strings"
	"testing"
	"time"
)

// An older open refund of the same sale (review of PR 4): on another card, on a
// clock that was wrong, and one that was never made.

func sale(p eventPayload, id string) eventPayload { p.OriginalSaleID = id; return p }

// lostOn is refund rf-1 of 300 on the first of two payments of sale s, no answer.
func lostOn(t *testing.T, made bool, s string) (r *rig, p1, p2 string) {
	t.Helper()
	r = newRig(t)
	p1, p2 = r.sell("s1", 1000), r.sell("s2", 1000)
	if made {
		r.b.lose, r.b.loseN = "refund", 1
	} else {
		r.b.drop = map[string]int{"refund": 1}
	}
	if _, reason := r.refund("rf-1", sale(one(p1, 300, 1000), s)); reason != declineUnknown {
		t.Fatalf("setup: %q", reason)
	}
	return r, p1, p2
}

func (r *rig) calls(do func()) (n int) {
	old := r.b.hook
	r.b.hook = func(string) { n++ }
	do()
	r.b.hook = old
	return n
}

// D1. No released till sends a decision.
func TestAnOlderRefundOnAnotherCardOfTheSaleBlocks(t *testing.T) {
	r, p1, p2 := lostOn(t, true, "sale-1")
	for _, wait := range []time.Duration{0, time.Hour, 60 * 24 * time.Hour} {
		r.clk.t = r.clk.t.Add(wait)
		if _, reason := r.refund("rf-2", sale(one(p2, 300, 1000), "sale-1")); reason != declineNotSent || r.refunded(p2) != 0 {
			t.Errorf("%s later: told %q, %d paid", wait, reason, r.refunded(p2))
		}
	}
	p := sale(one(p2, 300, 1000), "sale-1")
	p.OriginalPayments = append(p.OriginalPayments, origPayment{TransactionRef: p1, Amount: 1000, RefundedAmount: new(int64)})
	p.OriginalPayments[0].RefundAmount = &p.Amount
	if _, reason := r.refund("rf-3", p); reason != declineNotSent {
		t.Errorf("booked 0: %q", reason)
	}
	*p.OriginalPayments[1].RefundedAmount = 300
	if _, reason := r.refund("rf-4", p); reason != "" || r.refunded(p2) != 300 {
		t.Errorf("booked: %q, %d", reason, r.refunded(p2))
	}

	r, _, p2 = lostOn(t, true, "sale-1")
	r.later()
	if _, reason := r.refund("rf-2", closed(sale(one(p2, 300, 1000), "sale-1"), "rf-1", "refunded")); reason != "" {
		t.Errorf("closed as refunded: %q", reason)
	}

	r, p1, p2 = lostOn(t, false, "sale-1")
	r.clk.t = r.clk.t.Add(10*time.Minute - time.Second)
	if _, reason := r.refund("rf-2", sale(one(p2, 300, 1000), "sale-1")); reason != declineNotSent {
		t.Errorf("never made, too early: %q", reason)
	}
	r.clk.t = r.clk.t.Add(time.Second)
	r.f.denyAll = 500
	if _, reason := r.refund("rf-2", sale(one(p2, 300, 1000), "sale-1")); reason != declineNotSent {
		t.Errorf("not readable: %q", reason)
	}
	r.f.denyAll = 0
	if _, reason := r.refund("rf-2", sale(one(p2, 300, 1000), "sale-1")); reason != "" || r.refunded(p1) != 0 || r.refunded(p2) != 300 {
		t.Errorf("never made: %q, %d and %d", reason, r.refunded(p1), r.refunded(p2))
	}
	if _, reason := r.refund("rf-1", sale(one(p1, 300, 1000), "sale-1")); reason != declineUnknown || r.refunded(p1) != 0 {
		t.Errorf("the old one again: %q, %d", reason, r.refunded(p1))
	}
}

// Other sales are not stopped, and nothing more is asked at Dojo for them.
func TestAnOpenRefundStopsNoOtherSale(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s0", 1000)
	normal := r.calls(func() { _, _ = r.refund("rf-0", sale(one(pi, 300, 1000), "sale-0")) })
	if normal != 3 { // look, refund, look
		t.Errorf("a normal refund makes %d calls", normal)
	}
	for _, old := range []string{"sale-1", ""} { // "": a record of v0.2.0
		for _, this := range []string{"sale-2", ""} {
			r, _, p2 := lostOn(t, true, old)
			r.st.m["rf-damaged"] = []byte("{")
			n := r.calls(func() {
				if _, reason := r.refund("rf-2", sale(one(p2, 300, 1000), this)); reason != "" {
					t.Errorf("%q beside %q: %q", this, old, reason)
				}
			})
			if n != normal {
				t.Errorf("%q beside %q: %d calls, a normal one makes %d", this, old, n, normal)
			}
		}
	}
	// A damaged record of the same sale: it may be a refund that was made.
	r, _, p2 := lostOn(t, false, "sale-1")
	r.clk.t = r.clk.t.Add(time.Hour)
	r.st.m[refundName("rf-1")] = []byte("{")
	if _, reason := r.refund("rf-2", sale(one(p2, 300, 1000), "sale-1")); reason != declineNotSent {
		t.Errorf("a damaged record of the sale: %q", reason)
	}
}

// A record of v0.2.0 names no sale. When the till names its payment it counts.
func TestARecordWithoutASaleOnAPaymentTheTillNames(t *testing.T) {
	r, p1, p2 := lostOn(t, true, "")
	r.later()
	p := sale(one(p2, 300, 1000), "sale-1")
	p.OriginalPayments[0].RefundAmount = &p.Amount
	p.OriginalPayments = append(p.OriginalPayments, origPayment{TransactionRef: p1, Amount: 1000})
	if _, reason := r.refund("rf-2", p); reason != declineNotSent || r.refunded(p2) != 0 {
		t.Errorf("%q, %d", reason, r.refunded(p2))
	}
}

// D2. The clock was ahead at the first refund and was put right.
func TestAClockThatWasAheadBlocksOnlyForTheWait(t *testing.T) {
	for _, decision := range []string{"", "not_refunded"} {
		for _, amount := range []int64{300, 400} {
			r, pi := lost(t, false)
			start := r.clk.t.Add(-30 * 24 * time.Hour)
			r.clk.t = start
			p := one(pi, amount, 1000)
			if decision != "" {
				p = closed(p, "rf-1", decision)
			}
			if _, reason := r.refund("rf-2", p); reason != declineNotSent {
				t.Errorf("%q %d, at once: %q", decision, amount, reason)
			}
			if rec, _, _ := loadRefund(r.st, "rf-1"); rec.Legs[0].At != start.Unix() || rec.Legs[0].Last != start.Unix() {
				t.Errorf("%q %d: still in the future: %+v", decision, amount, rec.Legs[0])
			}
			wait, early := 2*time.Minute, 2*time.Minute-time.Second
			switch {
			case decision == "" && amount == 300:
				early = callAlive - time.Second // the same amount takes over the key
			case decision == "":
				wait, early = 10*time.Minute, 10*time.Minute-time.Second
			}
			r.clk.t = start.Add(early)
			if _, reason := r.refund("rf-2", p); reason != declineNotSent {
				t.Errorf("%q %d, too early: %q", decision, amount, reason)
			}
			r.clk.t = start.Add(wait)
			if _, reason := r.refund("rf-2", p); reason != "" || r.refunded(pi) != amount {
				t.Errorf("%q %d, after the wait: %q, %d", decision, amount, reason, r.refunded(pi))
			}
		}
	}
}

// D3. A manager's "refunded" is no money that Dojo shows.
func TestAManagersRefundedExplainsNoMoney(t *testing.T) {
	r, pi := lost(t, false) // rf-1 was never made, and is closed as refunded
	p := closed(one(pi, 200, 1000), "rf-1", "refunded")
	r.b.lose, r.b.loseN = "refund", 1
	if _, reason := r.refund("rf-2", p); reason != declineUnknown || r.refunded(pi) != 200 {
		t.Fatalf("setup: %q", reason)
	}
	r.later()
	if _, reason := r.refund("rf-3", closed(closed(one(pi, 100, 1000), "rf-1", "refunded"), "rf-2", "not_refunded")); reason != declineNotSent || r.refunded(pi) != 200 {
		t.Errorf("rf-2 was made: %q, %d paid", reason, r.refunded(pi))
	}
}

// D4. Never made, no decision, another amount.
func TestARefundThatWasNeverMadeDoesNotBlockWithoutEnd(t *testing.T) {
	r, pi := lost(t, false)
	start := r.clk.t.Add(-2 * time.Minute)
	for _, wait := range []time.Duration{2 * time.Minute, 10*time.Minute - time.Second} {
		r.clk.t = start.Add(wait)
		if _, reason := r.refund("rf-2", one(pi, 400, 1000)); reason != declineNotSent {
			t.Errorf("%s: %q", wait, reason)
		}
	}
	r.clk.t = start.Add(10 * time.Minute)
	r.f.nullRefunded, r.log = true, nil
	if _, reason := r.refund("rf-2", one(pi, 400, 1000)); reason != declineNotSent || !strings.Contains(strings.Join(r.log, "\n"), "does not say how much") {
		t.Errorf("no total: %q, log %q", reason, r.log)
	}
	r.f.nullRefunded = false
	if _, reason := r.refund("rf-2", one(pi, 400, 1000)); reason != "" || r.refunded(pi) != 400 {
		t.Errorf("after the wait: %q, %d", reason, r.refunded(pi))
	}
	if _, reason := r.refund("rf-1", one(pi, 300, 1000)); reason != declineUnknown || r.refunded(pi) != 400 {
		t.Errorf("the old one again: %q, %d", reason, r.refunded(pi))
	}

	// A total lower than before the old refund is no clear answer.
	r, pi = lost(t, false)
	rec, _, _ := loadRefund(r.st, "rf-1")
	rec.Legs[0].Base = 50
	_ = saveRefund(r.st, r.clk, rec)
	r.clk.t = r.clk.t.Add(time.Hour)
	if _, reason := r.refund("rf-2", one(pi, 400, 1000)); reason != declineNotSent {
		t.Errorf("a total that went down: %q", reason)
	}

	// A split refund of which nothing was made, and one of which half was made.
	for _, made := range []bool{false, true} {
		r := newRig(t)
		p1, p2 := r.sell("s1", 600), r.sell("s2", 400)
		if made {
			r.b.lose, r.b.loseN = "refund", 1
		} else {
			r.b.drop = map[string]int{"refund": 1}
		}
		_, _ = r.refund("rf-1", sale(split(p1, p2, 500, 300), "sale-1"))
		r.clk.t = r.clk.t.Add(10 * time.Minute)
		want := map[bool]string{false: "", true: declineNotSent}[made]
		if _, reason := r.refund("rf-2", sale(split(p1, p2, 90, 80), "sale-1")); reason != want || made && r.refunded(p2) != 0 {
			t.Errorf("split, made %v: %q, %d and %d", made, reason, r.refunded(p1), r.refunded(p2))
		}
	}
}

// Two decisions about one refund: the careful one counts, also for the wait.
func TestTheWaitHoldsWithBothDecisions(t *testing.T) {
	for _, order := range [][]string{{"refunded", "not_refunded"}, {"not_refunded", "refunded"}} {
		r := newRig(t)
		pi := r.sell("s1", 1000)
		r.b.drop = map[string]int{"refund": 1}
		_, _ = r.refund("rf-1", one(pi, 300, 1000))
		p := one(pi, 400, 1000)
		for _, d := range order {
			p = closed(p, "rf-1", d)
		}
		if _, reason := r.refund("rf-2", p); reason != declineNotSent {
			t.Errorf("%v: %q", order, reason)
		}
	}
}

// What the till has booked says nothing about a reversal: that sale was never made.
func TestAReversalDoesNotReadTheBookedAmount(t *testing.T) {
	r, pi := lost(t, true)
	p := one(pi, 400, 1000, 300)
	p.Reversal = true
	if _, reason := r.refund("rf-2", p); reason != declineNotSent || r.refunded(pi) != 300 {
		t.Errorf("%q, %d", reason, r.refunded(pi))
	}
}

// The clean-up takes the index files with the record.
func TestTheSaleIndexIsCleanedUp(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	_, _ = r.refund("rf-0", sale(one(pi, 1, 1000), "sale-1"))
	for i := range pruneAbove {
		r.st.m["rf-x"+nameHash(string(rune(i)))] = []byte("{}")
	}
	for range 20 {
		r.clk.t = r.clk.t.Add(refundKeep + 97*time.Second)
		prune(r.st, "rf-", r.clk.now(), refundKeep)
	}
	for n := range r.st.m {
		if strings.HasPrefix(n, "rs-") || strings.HasPrefix(n, "ri-") {
			t.Errorf("left: %s", n)
		}
	}
}

// both names both payments of the sale, as a till that knows them does; the
// refund goes to the first.
func both(p2, p1 string, amount int64, bookedOnP1 int64) eventPayload {
	p := sale(one(p2, amount, 1000), "sale-1")
	p.OriginalPayments[0].RefundAmount = &amount
	p.OriginalPayments = append(p.OriginalPayments, origPayment{TransactionRef: p1, Amount: 1000, RefundedAmount: &bookedOnP1})
	return p
}

func TestAnOlderRefundOnAnotherCardNeedsAClearAnswer(t *testing.T) {
	r, p1, p2 := lostOn(t, false, "sale-1")
	r.clk.t = r.clk.t.Add(5 * time.Minute)
	if _, reason := r.refund("rf-2", both(p2, p1, 300, 0)); reason != declineNotSent {
		t.Errorf("nothing shown and nothing booked, too early: %q", reason)
	}
	r.clk.t = r.clk.t.Add(time.Hour)
	r.f.nullRefunded, r.log = true, nil
	if _, reason := r.refund("rf-2", both(p2, p1, 300, 0)); reason != declineNotSent || r.refunded(p2) != 0 || !strings.Contains(strings.Join(r.log, "\n"), "does not say how much") {
		t.Errorf("no total: %q, %q", reason, r.log)
	}
}

// A refund that was written down and not sent: its call may run now, or it was
// stopped before it sent anything.
func TestAPreparedRefundOnAnotherCard(t *testing.T) {
	r, p1, p2 := lostOn(t, false, "sale-1")
	rec, _, _ := loadRefund(r.st, "rf-1")
	rec.Legs[0].State = legPrepared
	_ = saveRefund(r.st, r.clk, rec)
	r.clk.t = r.clk.t.Add(callAlive - time.Second)
	if _, reason := r.refund("rf-2", sale(one(p2, 300, 1000), "sale-1")); reason != declineNotSent {
		t.Errorf("it may run now: %q", reason)
	}
	r.clk.t = r.clk.t.Add(time.Second)
	r.f.intents[p1].Refunded = 50 // not its money
	n := r.calls(func() {
		if _, reason := r.refund("rf-2", sale(one(p2, 300, 1000), "sale-1")); reason != "" {
			t.Errorf("stopped: %q", reason)
		}
	})
	if n != 3 {
		t.Errorf("%d calls", n)
	}
}

// A finished refund is answered from its own record.
func TestARepeatIsNotStoppedByAnOlderRefundOnAnotherCard(t *testing.T) {
	r := newRig(t)
	p1, p2 := r.sell("s1", 1000), r.sell("s2", 1000)
	if _, reason := r.refund("rf-2", sale(one(p2, 100, 1000), "sale-1")); reason != "" {
		t.Fatal(reason)
	}
	r.b.lose, r.b.loseN = "refund", 1
	_, _ = r.refund("rf-1", sale(one(p1, 300, 1000), "sale-1"))
	if _, reason := r.refund("rf-2", sale(one(p2, 100, 1000), "sale-1")); reason != "" || r.refunded(p2) != 100 {
		t.Errorf("%q, %d", reason, r.refunded(p2))
	}
}
