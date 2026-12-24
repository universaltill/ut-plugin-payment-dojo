package main

// Refunds nobody can vouch for (ut-docs#8576): one record per refund, kept and
// read back before anything is sent; a retry looks first; no refusal on a retry
// frees a refund; time alone never makes one "not refunded".

import (
	"strings"
	"testing"
	"time"
)

func one(pi string, amount, paid int64, booked ...int64) eventPayload {
	o := origPayment{TransactionRef: pi, Amount: paid}
	if len(booked) > 0 {
		o.RefundedAmount = &booked[0]
	}
	return eventPayload{Amount: amount, Currency: "GBP", TransactionRef: pi, OriginalPayments: []origPayment{o}}
}

func (r *rig) refund(id string, p eventPayload) (string, string) {
	r.b.bindRefund(1<<40, "*")
	return refundMain(r.b, r.clk, r.st, refundEv(id, p))
}

// later: the first call is over (a plugin call lives 30 s at most).
func (r *rig) later() { r.clk.t = r.clk.t.Add(2 * time.Minute) }

func (r *rig) refunded(pi string) int64 { return r.f.intents[pi].Refunded }

func TestNoRefusalOnARetryFreesARefund(t *testing.T) {
	cases := map[string]func(r *rig, pi string) eventPayload{
		"Dojo refuses the repeat": func(r *rig, pi string) eventPayload { r.f.refundStatus = 400; return one(pi, 300, 1000) },
		"bad key":                 func(r *rig, pi string) eventPayload { r.f.denyAll = 401; return one(pi, 300, 1000) },
		"not connected":           func(r *rig, pi string) eventPayload { r.b.connect = false; return one(pi, 300, 1000) },
		"another amount":          func(r *rig, pi string) eventPayload { return one(pi, 200, 1000) },
		"no original":             func(r *rig, pi string) eventPayload { return eventPayload{Amount: 300, Currency: "GBP"} },
		"record unreadable":       func(r *rig, pi string) eventPayload { r.breakStorage("read"); return one(pi, 300, 1000) },
	}
	for name, change := range cases {
		r := newRig(t)
		pi := r.sell("s1", 1000)
		r.b.drop = map[string]int{"refund": 1}
		if _, reason := r.refund("rf", one(pi, 300, 1000)); reason != declineUnknown {
			t.Fatalf("setup: %q", reason)
		}
		if _, reason := r.refund("rf", change(r, pi)); reason != declineUnknown {
			t.Errorf("%s: want outcome_unknown, got %q", name, reason)
		}
	}
}

func TestARefundWithoutARecordIsNotSent(t *testing.T) {
	for _, mode := range []string{"refuse", "drop"} {
		r := newRig(t)
		pi := r.sell("s1", 1000)
		r.breakStorage(mode)
		if _, reason := r.refund("rf", one(pi, 300, 1000)); reason != declineNotSent {
			t.Errorf("%s: want refund_not_sent, got %q", mode, reason)
		}
		if r.refunded(pi) != 0 {
			t.Errorf("%s: refunded without a record", mode)
		}
	}
}

// Two refunds of one payment at the same moment: at most one is sent, and the
// one that is not sent says so.
func TestTwoRefundsAtOnceNeverBothGoUnnoticed(t *testing.T) {
	for _, op := range []string{"intent_get", "refund"} {
		r := newRig(t)
		pi := r.sell("s1", 1000)
		var inner string
		r.b.hook = func(o string) {
			if o != op {
				return
			}
			r.b.hook = nil
			_, inner = r.refund("rf-2", one(pi, 300, 1000))
		}
		_, outer := r.refund("rf-1", one(pi, 300, 1000))
		sent := 0
		for _, reason := range []string{inner, outer} {
			switch reason {
			case "":
				sent++
			case declineNotSent, declineUnknown:
			default:
				t.Errorf("%s: odd answer %q", op, reason)
			}
		}
		if got := r.refunded(pi); got != int64(sent)*300 {
			t.Errorf("%s: %d told as refunded, %d minor units moved (outer %q, inner %q)", op, sent, got, outer, inner)
		}
	}
}

// The answer of a refund is lost, a manager closes it, and the cashier refunds
// the same goods again under a new id.
func TestTheSameAmountAgainAfterALostAnswerCountsOnce(t *testing.T) {
	t.Run("it went through, the till does not know", func(t *testing.T) {
		r := newRig(t)
		pi := r.sell("s1", 1000)
		r.b.lose, r.b.loseN = "refund", 1
		if _, reason := r.refund("rf-1", one(pi, 300, 1000, 0)); reason != declineUnknown {
			t.Fatal(reason)
		}
		r.later()
		// The money shows: Dojo may have forgotten the key, so nothing is
		// sent. A manager closes it.
		if _, reason := r.refund("rf-2", one(pi, 300, 1000, 0)); reason != declineUnknown {
			t.Fatalf("got %q", reason)
		}
		if r.refunded(pi) != 300 {
			t.Fatalf("300 once, got %d", r.refunded(pi))
		}
	})
	t.Run("it never arrived", func(t *testing.T) {
		r := newRig(t)
		pi := r.sell("s1", 1000)
		r.b.drop = map[string]int{"refund": 1}
		_, _ = r.refund("rf-1", one(pi, 300, 1000, 0))
		r.later()
		if _, reason := r.refund("rf-2", one(pi, 300, 1000, 0)); reason != "" || r.refunded(pi) != 300 {
			t.Fatalf("got %q, %d", reason, r.refunded(pi))
		}
		if n := len(r.b.keys); r.b.keys[n-1] != r.lastKeyOf("rf-1", pi, 300) {
			t.Fatal("the repeat must carry the FIRST refund's key, or a late first one pays twice")
		}
	})
	t.Run("another amount while it is open", func(t *testing.T) {
		r := newRig(t)
		pi := r.sell("s1", 1000)
		r.b.drop = map[string]int{"refund": 1}
		_, _ = r.refund("rf-1", one(pi, 300, 1000, 0))
		r.clk.t = r.clk.t.Add(90 * 24 * time.Hour) // time proves nothing
		if _, reason := r.refund("rf-2", one(pi, 200, 1000, 0)); reason != declineNotSent || r.refunded(pi) != 0 {
			t.Fatalf("got %q, %d", reason, r.refunded(pi))
		}
	})
	t.Run("another amount after it went through", func(t *testing.T) {
		r := newRig(t)
		pi := r.sell("s1", 1000)
		r.b.lose, r.b.loseN = "refund", 1
		_, _ = r.refund("rf-1", one(pi, 300, 1000, 0))
		r.later()
		if _, reason := r.refund("rf-2", one(pi, 200, 1000, 0)); reason != "" || r.refunded(pi) != 500 {
			t.Fatalf("got %q, %d", reason, r.refunded(pi))
		}
	})
}

// Dojo does not say how long it remembers an idempotency key. Money that shows
// on the payment later than the key can be trusted is a person's decision.
func TestARetryMuchLaterDoesNotSendWhenTheMoneyShows(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	r.b.lose, r.b.loseN = "refund", 1
	_, _ = r.refund("rf-1", one(pi, 300, 1000))
	r.f.refunds = map[string]string{} // Dojo forgot the key
	r.clk.t = r.clk.t.Add(48 * time.Hour)
	if _, reason := r.refund("rf-1", one(pi, 300, 1000)); reason != declineUnknown {
		t.Fatalf("got %q", reason)
	}
	if r.refunded(pi) != 300 {
		t.Fatalf("refunded twice: %d", r.refunded(pi))
	}
}

// A declined refund told to the till is over: the same id again is a first try.
func TestARefusedRefundCanBeTriedAgain(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	r.f.refundStatus = 400
	if _, reason := r.refund("rf-1", one(pi, 300, 1000)); reason != declineRefundDenied {
		t.Fatal(reason)
	}
	r.f.refundStatus = 0
	if _, reason := r.refund("rf-2", one(pi, 200, 1000)); reason != "" {
		t.Fatalf("a refused refund blocks nothing: %q", reason)
	}
	if _, reason := r.refund("rf-1", one(pi, 300, 1000)); reason != "" || r.refunded(pi) != 500 {
		t.Fatalf("got %q, %d", reason, r.refunded(pi))
	}
}

func TestDojosAnswersToARefund(t *testing.T) {
	for status, want := range map[int]string{400: declineRefundDenied, 403: declineRefundDenied, 404: declineRefundDenied,
		401: declineAuthFailed, 408: declineUnknown, 409: declineUnknown, 422: declineUnknown, 429: declineUnknown, 500: declineUnknown, 503: declineUnknown} {
		r := newRig(t)
		pi := r.sell("s1", 1000)
		r.f.refundStatus = status
		if _, reason := r.refund("rf", one(pi, 300, 1000)); reason != want {
			t.Errorf("%d: want %s, got %q", status, want, reason)
		}
	}
}

func split(p1, p2 string, a, b int64) eventPayload {
	return eventPayload{Amount: a + b, Currency: "GBP", OriginalPayments: []origPayment{
		{TransactionRef: p1, Amount: 600, RefundAmount: &a}, {TransactionRef: p2, Amount: 400, RefundAmount: &b}}}
}

func TestSplitRefundThatStopsHalfwayIsPartialAndTheRepeatSendsOnlyTheRest(t *testing.T) {
	for _, how := range []string{"refused", "lost", "never arrived"} {
		r := newRig(t)
		p1, p2 := r.sell("s1", 600), r.sell("s2", 400)
		n := 0
		r.b.hook = func(op string) {
			if op != "refund" {
				return
			}
			if n++; n == 2 {
				switch how {
				case "refused":
					r.f.refundStatus = 400
				case "lost":
					r.b.lose, r.b.loseN = "refund", 1
				default:
					r.b.drop = map[string]int{"refund": 1}
				}
			}
		}
		if _, reason := r.refund("rf", split(p1, p2, 500, 300)); reason != declineRefundPart {
			t.Errorf("%s: want refund_partial, got %q", how, reason)
		}
		r.b.hook, r.f.refundStatus = nil, 0
		r.later() // a repeat waits two minutes after the first send
		want := ""
		if how == "lost" {
			want = declineRefundPart // the second part shows: never sent again
		}
		if _, reason := r.refund("rf", split(p1, p2, 500, 300)); reason != want {
			t.Errorf("%s: the repeat: %q", how, reason)
		}
		if r.refunded(p1) != 500 || r.refunded(p2) != 300 {
			t.Errorf("%s: got %d and %d", how, r.refunded(p1), r.refunded(p2))
		}
	}
}

// The done record of a finished refund cannot be saved: the money went, so the
// answer is approved, and nothing goes twice: a repeat is unknown.
func TestARefundThatWentIsApprovedEvenWhenItsEndCannotBeSaved(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	r.b.after = func(op string) {
		if op == "refund" {
			r.breakStorage("refuse")
		}
	}
	if _, reason := r.refund("rf", one(pi, 300, 1000)); reason != "" {
		t.Fatalf("got %q", reason)
	}
	r.fixStorage()
	r.b.after = nil
	if _, reason := r.refund("rf", one(pi, 300, 1000)); reason != declineUnknown || r.refunded(pi) != 300 {
		t.Fatalf("the repeat: %q, %d", reason, r.refunded(pi))
	}
}

// No time left for a whole call: say so before sending, not after.
func TestARefundIsNotStartedWithoutTimeForTheCall(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	r.b.bindRefund(1<<40, "*")
	sb := &slowBroker{inner: r.b, clk: r.clk, d: 16 * time.Second}
	if _, reason := refundMain(sb, r.clk, r.st, refundEv("rf", one(pi, 300, 1000))); reason != declineNotSent {
		t.Fatalf("got %q", reason)
	}
	if r.refunded(pi) != 0 {
		t.Fatal("nothing may have moved")
	}
}

func TestRefundAfterPartialCaptureStopsAtWhatWasTaken(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	in := r.f.intents[pi]
	in.Captures = []fCapture{{400, "Successful"}}
	if _, reason := r.refund("rf", one(pi, 500, 1000)); reason != declineBadRefundAmt {
		t.Fatalf("got %q", reason)
	}
	if _, reason := r.refund("rf2", one(pi, 400, 1000)); reason != "" {
		t.Fatalf("got %q", reason)
	}
}

func TestRefundLeavesNoIdInTheLog(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	r.b.lose, r.b.loseN = "refund", 1
	_, _ = r.refund("rf-1", one(pi, 300, 1000))
	_, _ = r.refund("rf-2", one(pi, 300, 1000))
	for _, l := range r.log {
		if strings.Contains(l, pi) || strings.Contains(l, "re_sandbox") {
			t.Fatalf("log: %s", l)
		}
	}
}

// The WHOLE payment went back, the answer was lost, and the cashier refunds it
// again under a new id: Dojo now calls the payment Refunded. Nothing is sent.
func TestAFullRefundWithALostAnswerIsNotPaidTwice(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	r.b.lose, r.b.loseN = "refund", 1
	if _, reason := r.refund("rf-1", one(pi, 1000, 1000, 0)); reason != declineUnknown {
		t.Fatal(reason)
	}
	r.later()
	if _, reason := r.refund("rf-2", one(pi, 1000, 1000, 0)); reason != declineUnknown || r.refunded(pi) != 1000 {
		t.Fatalf("got %q, %d", reason, r.refunded(pi))
	}
	if _, reason := r.refund("rf-3", one(pi, 1000, 1000, 1000)); reason != declineRefundDenied {
		t.Fatalf("nothing is left: %q", reason)
	}
}

// Money went back that this till did not book (another till, Dojo's portal). A
// refund that this money could already be is not sent; a larger one is.
func TestMoneyTheTillDidNotBookStopsARefundItCouldBe(t *testing.T) {
	for _, c := range []struct {
		amount, booked int64
		want           string
	}{{300, 0, declineNotSent}, {200, 0, declineNotSent}, {400, 0, ""}, {300, 300, ""}, {100, 250, ""}} {
		r := newRig(t)
		pi := r.sell("s1", 1000)
		r.f.intents[pi].Refunded = 300 // not by this till
		if _, reason := r.refund("rf", one(pi, c.amount, 1000, c.booked)); reason != c.want {
			t.Errorf("%+v: got %q", c, reason)
		}
	}
	// The till cannot say what it booked: nothing is compared.
	r := newRig(t)
	pi := r.sell("s1", 1000)
	r.f.intents[pi].Refunded = 300
	if _, reason := r.refund("rf", one(pi, 300, 1000)); reason != "" {
		t.Errorf("got %q", reason)
	}
}

// A lost refund that a later one found on the payment explains its money for good.
func TestMoneyOfAFoundRefundDoesNotStopLaterOnes(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	r.b.lose, r.b.loseN = "refund", 1
	_, _ = r.refund("rf-1", one(pi, 300, 1000, 0))
	r.later()
	if _, reason := r.refund("rf-2", one(pi, 200, 1000, 0)); reason != "" {
		t.Fatal(reason)
	}
	r.later()
	if _, reason := r.refund("rf-3", one(pi, 100, 1000, 200)); reason != "" || r.refunded(pi) != 600 {
		t.Fatalf("got %q, %d", reason, r.refunded(pi))
	}
}

// One payment listed twice: both parts would carry the same key, and Dojo
// would pay only one of them.
func TestOnePaymentListedTwiceIsRefusedBeforeAnythingIsSent(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 600)
	p := split(pi, pi, 200, 200)
	if _, reason := r.refund("rf", p); reason != declineUnknownOrig || r.refunded(pi) != 0 {
		t.Fatalf("got %q, %d", reason, r.refunded(pi))
	}
}
