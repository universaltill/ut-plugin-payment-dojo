package main

import "testing"

func (r *rig) hold(ev string, amount int64) outcome {
	r.b.bindAuthorize(amount, "GBP")
	r.f.nextScript = []string{"Initiated", "Authorized"}
	c := &charger{b: r.b, clk: r.clk, st: r.st, opts: r.opts, start: r.clk.now(),
		req: request{Event: ev, Reader: refOK, Amount: amount, Currency: "GBP", Hold: true}}
	return c.run()
}

func holdEv(id, ref string, amount, held int64) event {
	return event{ID: id, Payload: eventPayload{Amount: amount, HeldAmount: held, Currency: "GBP", TransactionRef: ref, AuthorizeRequestID: "h1"}}
}

func (r *rig) capture(t *testing.T, ev event) map[string]any {
	t.Helper()
	return asMap(t, captureAnswer(r.b, r.clk, r.st, ev))
}

func (r *rig) release(t *testing.T, ev event) map[string]any {
	t.Helper()
	return asMap(t, releaseAnswer(r.b, r.clk, r.st, ev))
}

func heldRig(t *testing.T) (*rig, string) {
	r := newRig(t)
	r.opts = allOn
	o := r.hold("h1", 5000)
	if !o.approved || !o.held {
		t.Fatalf("hold: %+v", o)
	}
	return r, o.ref
}

func TestAHoldTakesNoMoneyAndIsOffByDefault(t *testing.T) {
	r := newRig(t)
	if o := r.hold("h0", 5000); o.reason != declineNoHold || len(r.f.reqs) != 0 {
		t.Fatalf("preview off: %+v %v", o, r.f.reqs)
	}
	r, ref := heldRig(t)
	if in := r.f.intents[ref]; !in.Manual || in.Status != "Authorized" || len(in.Captures) != 0 {
		t.Fatalf("intent: %+v", in)
	}
	if m := r.status(t, "h1", 5000); m["outcome"] != "approved" || m["held"] != true {
		t.Fatalf("status of the hold: %v", m)
	}
	// A machine that charged instead of holding is not reported as a hold.
	r.b.bindAuthorize(700, "GBP")
	r.f.nextScript = []string{"Captured"}
	c := &charger{b: r.b, clk: r.clk, st: r.st, opts: allOn, start: r.clk.now(), req: request{Event: "h2", Reader: refOK, Amount: 700, Currency: "GBP", Hold: true}}
	if o := c.run(); o.approved {
		t.Fatalf("got %+v", o)
	}
}

func TestCapturePartOfAHoldOnceOnly(t *testing.T) {
	r, ref := heldRig(t)
	ev := holdEv("capture:h1:1", ref, 4200, 5000)
	for i := range 3 {
		if m := r.capture(t, ev); m["ok"] != true || m["captured_amount"] != 4200.0 {
			t.Fatalf("time %d: %v", i, m)
		}
	}
	for name, other := range map[string]event{"another id": holdEv("capture:h1:2", ref, 4200, 5000), "another amount": holdEv("capture:h1:1", ref, 100, 5000)} {
		if m := r.capture(t, other); m["ok"] != false || m["error"] != declineUnknown {
			t.Errorf("%s: %v", name, m)
		}
	}
	if m := r.release(t, holdEv("release:h1:1", ref, 0, 5000)); m["ok"] != false || m["error"] == "hold_gone" || m["error"] == "still_held" {
		t.Errorf("released after a capture: %v", m)
	}
	if n := len(r.f.intents[ref].Captures); n != 1 {
		t.Fatalf("%d captures", n)
	}
}

func TestACaptureWhoseAnswerWasLostIsNeverSentAgain(t *testing.T) {
	r, ref := heldRig(t)
	ev := holdEv("capture:h1:1", ref, 1000, 5000)
	r.b.lose, r.b.loseN = opCapture, 1
	if m := r.capture(t, ev); m["error"] != declineUnknown {
		t.Fatalf("got %v", m)
	}
	if m := r.capture(t, ev); m["ok"] != true {
		t.Fatalf("Dojo shows it: %v", m)
	}
	r, ref = heldRig(t)
	ev = holdEv("capture:h1:1", ref, 1000, 5000)
	r.b.drop = map[string]int{opCapture: 1}
	for i := range 3 {
		if m := r.capture(t, ev); m["error"] != declineUnknown {
			t.Fatalf("time %d: %v", i, m)
		}
	}
	if m := r.release(t, holdEv("release:h1:1", ref, 0, 5000)); m["error"] != declineUnknown {
		t.Fatalf("release behind an open capture: %v", m)
	}
	if r.count("POST /payment-intents/"+ref) != 0 {
		t.Fatal("sent again")
	}
}

func TestARefusedCaptureLeavesTheHold(t *testing.T) {
	r, ref := heldRig(t)
	r.f.captureCode = 409
	if m := r.capture(t, holdEv("capture:h1:1", ref, 1000, 5000)); m["error"] != "still_held" {
		t.Fatalf("got %v", m)
	}
	for _, code := range []int{500, 408} {
		r2, ref2 := heldRig(t)
		r2.f.captureCode = code
		if m := r2.capture(t, holdEv("capture:h1:1", ref2, 1000, 5000)); m["error"] != declineUnknown {
			t.Errorf("%d: %v", code, m)
		}
	}
	r.f.captureCode = 0
	if m := r.capture(t, holdEv("capture:h1:2", ref, 1000, 5000)); m["ok"] != true {
		t.Fatalf("the next try: %v", m)
	}
}

func TestCaptureNeedsARecordAndASaneAmount(t *testing.T) {
	r, ref := heldRig(t)
	for _, a := range []int64{0, -1, 5001} {
		if m := r.capture(t, holdEv("capture:h1:1", ref, a, 5000)); m["ok"] != false {
			t.Errorf("%d: %v", a, m)
		}
	}
	for _, mode := range []string{"refuse", "drop", "read"} {
		r.breakStorage(mode)
		if m := r.capture(t, holdEv("capture:h1:1", ref, 1000, 5000)); m["ok"] != false {
			t.Errorf("%s: %v", mode, m)
		}
	}
	if len(r.f.intents[ref].Captures) != 0 {
		t.Fatal("captured without a record")
	}
}

func TestReleaseAndAHoldThatIsGone(t *testing.T) {
	r, ref := heldRig(t)
	r.f.reverseCode = 409
	if m := r.release(t, holdEv("release:h1:1", ref, 0, 5000)); m["error"] != "still_held" {
		t.Fatalf("got %v", m)
	}
	r.f.reverseCode = 0
	r.b.drop = map[string]int{opReversal: 1}
	if m := r.release(t, holdEv("release:h1:2", ref, 0, 5000)); m["error"] != declineUnknown {
		t.Fatalf("lost: %v", m)
	}
	for range 2 {
		if m := r.release(t, holdEv("release:h1:2", ref, 0, 5000)); m["ok"] != true {
			t.Fatalf("got %v", m)
		}
	}
	if m := r.capture(t, holdEv("capture:h1:1", ref, 1000, 5000)); m["error"] != "hold_gone" {
		t.Fatalf("got %v", m)
	}
}

func TestStatusOfCaptureAndRelease(t *testing.T) {
	ask := func(r *rig, ref, kind, id string, amount int64) any {
		return asMap(t, statusAnswer(r.b, r.clk, r.st, eventPayload{Kind: kind, AuthorizeRequestID: id, Amount: amount, Currency: "GBP", TransactionRef: ref}))["outcome"]
	}
	r, ref := heldRig(t)
	if got := ask(r, ref, "capture", "capture:h1:1", 1000); got != "declined" {
		t.Errorf("never sent: %v", got)
	}
	if got := ask(r, ref, "release", "release:h1:1", 5000); got != "pending" {
		t.Errorf("not released: %v", got)
	}
	r.b.drop = map[string]int{opCapture: 1}
	_ = r.capture(t, holdEv("capture:h1:1", ref, 1000, 5000))
	if got := ask(r, ref, "capture", "capture:h1:1", 1000); got != "pending" {
		t.Errorf("sent, not shown: %v", got)
	}
	r, ref = heldRig(t)
	_ = r.capture(t, holdEv("capture:h1:1", ref, 1000, 5000))
	if got := ask(r, ref, "capture", "capture:h1:1", 1000); got != "approved" {
		t.Errorf("captured: %v", got)
	}
	if got := ask(r, ref, "capture", "capture:h1:2", 1000); got != "pending" {
		t.Errorf("another capture's id: %v", got)
	}
	// The captured part can be refunded, not more.
	if _, reason := r.refund("rf", one(ref, 1001, 5000)); reason != declineBadRefundAmt {
		t.Errorf("over-refund: %q", reason)
	}
	if _, reason := r.refund("rf2", one(ref, 1000, 5000)); reason != "" {
		t.Errorf("refund: %q", reason)
	}
}

// Not reachable on a till: the relay op is not in the manifest.
func TestRaiseAHoldToANewTotal(t *testing.T) {
	r, ref := heldRig(t)
	p := eventPayload{Amount: 7000, Currency: "GBP", TransactionRef: ref}
	if m := asMap(t, raiseHold(r.b, r.clk, r.st, true, p)); m["ok"] == true {
		t.Fatalf("the manifest has no such op: %v", m)
	}
	r.b.allowUndeclared()
	r.b.lose, r.b.loseN = opRaiseHold, 1
	for range 2 {
		if m := asMap(t, raiseHold(r.b, r.clk, r.st, true, p)); m["ok"] != true || m["held_amount"] != 7000.0 {
			t.Fatalf("got %v", m)
		}
	}
	if r.f.intents[ref].Amount != 7000 {
		t.Fatalf("raised twice: %d", r.f.intents[ref].Amount)
	}
	p.Amount = 100
	if m := asMap(t, raiseHold(r.b, r.clk, r.st, true, p)); m["ok"] == true {
		t.Fatalf("lowered: %v", m)
	}
}

// ---- refunds on the machine (not reachable on a till) ----

func (r *rig) cardRefund(id string, unlinked, approved bool, ref string, amount int64) (string, string) {
	return cardRefund(r.b, r.clk, r.st, r.opts, unlinked, approved, event{ID: id, Payload: eventPayload{Amount: amount, Currency: "GBP", ReaderID: refOK, TransactionRef: ref}})
}

func TestCardRefundsAreShutEverywhere(t *testing.T) {
	r := newRig(t)
	if _, why := r.cardRefund("c1", true, true, "", 500); why != "disabled" {
		t.Errorf("preview off: %q", why)
	}
	r.opts = allOn
	if _, why := r.cardRefund("c1", true, false, "", 500); why != "not_permitted" {
		t.Errorf("no manager: %q", why)
	}
	if ref, why := r.cardRefund("c2", true, true, "", 500); why == "" || ref != "" || r.f.cardRefunds != 0 {
		t.Errorf("the manifest has no such op: %q %q", ref, why)
	}
}

func TestUnlinkedRefundIsSentOnceAndALostCreateStaysUnknown(t *testing.T) {
	r := newRig(t)
	r.opts = allOn
	r.b.allowUndeclared()
	for range 2 {
		if _, why := r.cardRefund("c1", true, true, "", 500); why != "" {
			t.Fatalf("got %q", why)
		}
	}
	if r.f.cardRefunds != 500 {
		t.Fatalf("paid back %d", r.f.cardRefunds)
	}
	r.b.lose, r.b.loseN = opUnlinkedCard, 1
	for range 3 {
		if _, why := r.cardRefund("c2", true, true, "", 500); why != declineUnknown {
			t.Fatalf("got %q", why)
		}
	}
	if len(r.f.order) != 2 {
		t.Fatalf("a second session: %v", r.f.order)
	}
	r.breakStorage("drop")
	if _, why := r.cardRefund("c3", true, true, "", 500); why != declineNotSent || len(r.f.order) != 2 {
		t.Fatalf("without a record: %q", why)
	}
}

func TestMatchedRefundEndsAndItsChecks(t *testing.T) {
	for script, want := range map[string]string{"Captured": "", "Declined": declineRefundDenied, "Canceled": declineCancelled, "Expired": declineUnknown, "Initiated": declineUnknown} {
		r := newRig(t)
		pi := r.sell("s1", 1000)
		r.opts = allOn
		r.b.allowUndeclared()
		r.f.nextScript = []string{"Initiated", "Initiated", script}
		if _, why := r.cardRefund("c1", false, false, pi, 400); why != want {
			t.Errorf("%s: want %q, got %q", script, want, why)
		}
	}
	r := newRig(t)
	pi := r.sell("s1", 1000)
	r.opts = allOn
	r.b.allowUndeclared()
	if _, why := r.cardRefund("c1", false, false, pi, 1001); why != declineBadRefundAmt {
		t.Errorf("too much: %q", why)
	}
	r.b.drop = map[string]int{"refund": 1}
	_, _ = r.refund("rf", one(pi, 300, 1000))
	if _, why := r.cardRefund("c2", false, false, pi, 300); why != declineNotSent {
		t.Errorf("an open refund on the same payment: %q", why)
	}
}
