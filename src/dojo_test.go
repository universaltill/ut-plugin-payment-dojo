package main

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

type rig struct {
	f    *fakeDojo
	b    *fakeBroker
	clk  *fakeClock
	st   *memBlobs
	opts options
	log  []string
}

func newRig(t *testing.T) *rig {
	f := newFake(t)
	r := &rig{f: f, b: newBroker(f, loadManifest(t)), clk: &fakeClock{t: t0}, st: &memBlobs{m: map[string][]byte{}}}
	r.b.bindRefund(1<<40, "*")
	old := logHook
	logHook = func(m string) { r.log = append(r.log, m) }
	t.Cleanup(func() { logHook = old })
	return r
}

func (r *rig) breakStorage(mode string) { r.st.mode = mode }
func (r *rig) fixStorage()              { r.st.mode = "" }

// lastKeyOf is the idempotency key of refund id's leg on pi.
func (r *rig) lastKeyOf(id, pi string, amount int64) string { return refundKey(id, pi, amount) }

func (r *rig) pay(event, reader string, amount int64, cur string) outcome {
	r.b.bindAuthorize(amount, strings.ToUpper(cur))
	c := &charger{b: r.b, clk: r.clk, st: r.st, opts: r.opts, start: r.clk.now(),
		req: request{Event: event, Reader: reader, Amount: amount, Currency: cur}}
	return c.run()
}

func (r *rig) count(prefix string) int {
	n := 0
	for _, q := range r.f.reqs {
		if strings.HasPrefix(q, prefix) {
			n++
		}
	}
	return n
}

func TestSaleApprovedReadsTheIntentBack(t *testing.T) {
	r := newRig(t)
	o := r.pay("evt-1", refOK, 1250, "GBP")
	if !o.approved || !strings.HasPrefix(o.ref, "pi_sandbox_") || o.auth != "AUTH01" || o.tip != 0 {
		t.Fatalf("want approved with the intent as reference, got %+v", o)
	}
	if r.count("POST /payment-intents") != 1 || r.count("POST /terminal-sessions") != 1 {
		t.Fatalf("one intent and one session expected, got %v", r.f.reqs)
	}
	last := r.f.reqs[len(r.f.reqs)-1]
	if !strings.HasPrefix(last, "GET /payment-intents/") {
		t.Fatalf("the final state is read from the payment intent, got %q", last)
	}
}

func TestSaleTipIsReadBackAndReported(t *testing.T) {
	r := newRig(t)
	r.f.tip = 150
	if o := r.pay("evt-1", refOK, 1000, "GBP"); !o.approved || o.tip != 150 {
		t.Fatalf("want tip 150, got %+v", o)
	}
}

func TestSaleDeclinedReusesTheIntentOnRetry(t *testing.T) {
	r := newRig(t)
	for i := 0; i < 2; i++ {
		if o := r.pay("evt-1", refDec, 500, "GBP"); o.approved || o.reason != declineCardDeclined {
			t.Fatalf("try %d: want card_declined, got %+v", i, o)
		}
	}
	if r.count("POST /payment-intents") != 1 {
		t.Fatalf("Dojo: re-use the payment intent when a sale is re-attempted, got %v", r.f.reqs)
	}
	if r.count("POST /terminal-sessions") != 2 {
		t.Fatalf("a declined session is never reused: want 2 sessions, got %v", r.f.reqs)
	}
}

func TestExpiredSessionIsUnknownAndNeverRetriedBehindTheCashier(t *testing.T) {
	r := newRig(t)
	for i := 0; i < 2; i++ {
		if o := r.pay("evt-1", refExp, 500, "GBP"); o.approved || o.reason != declineUnknown {
			t.Fatalf("try %d: Expired = result cannot be confirmed = outcome_unknown, got %+v", i, o)
		}
	}
	if r.count("POST /terminal-sessions") != 1 {
		t.Fatalf("an Expired session must not start a second charge, got %v", r.f.reqs)
	}
}

func TestSignatureStepNeverAnsweredByGuessEndsUnknownAndRetrySettles(t *testing.T) {
	r := newRig(t)
	o := r.pay("evt-1", refSig, 500, "GBP")
	if o.approved || o.reason != declineUnknown {
		t.Fatalf("a signature check still open at the deadline is unknown, got %+v", o)
	}
	if r.count("PUT /terminal-sessions/") == 0 {
		t.Fatal("a cancel must be requested at the deadline (Dojo refuses it once the card is in, which is fine)")
	}
	for _, q := range r.f.reqs {
		if strings.HasSuffix(q, "/signature") {
			t.Fatalf("the plugin never accepts or rejects a signature by itself: %q", q)
		}
	}
	// Dojo finalises an unanswered signature as accepted after 80 s: the next tap settles it.
	r.f.sessions[r.f.order[0]].Script = []string{"Captured"}
	r.f.sessions[r.f.order[0]].I = 0
	r.clk.t = t0.Add(time.Minute)
	if o := r.pay("evt-1", refSig, 500, "GBP"); !o.approved {
		t.Fatalf("the same sale settles the same session, got %+v", o)
	}
	if r.count("POST /terminal-sessions") != 1 {
		t.Fatalf("settling must not create another session, got %v", r.f.reqs)
	}
}

func TestNoCardPresentedCancelsAtTheDeadlineAsReaderTimeout(t *testing.T) {
	r := newRig(t)
	o := r.pay("evt-1", refHang, 500, "GBP")
	if o.approved || o.reason != declineTimeout {
		t.Fatalf("want reader_timeout after a cancel that Dojo accepted, got %+v", o)
	}
	if got := r.clk.now().Sub(t0); got > planFor(0).hard+2*time.Second {
		t.Fatalf("must stop by the hard deadline, ran %v", got)
	}
}

func TestRefusedSessionCancelsTheUnusedIntentAndMakesNoCharge(t *testing.T) {
	cases := map[string]string{refBusy: declineBusy, refOff: declineOffline}
	for ref, want := range cases {
		r := newRig(t)
		if o := r.pay("evt-1", ref, 500, "GBP"); o.approved || o.reason != want {
			t.Fatalf("%s: want %s, got %+v", ref, want, o)
		}
		for _, in := range r.f.intents {
			if in.Status != "Canceled" {
				t.Fatalf("%s: the unused intent must be cancelled, is %s", ref, in.Status)
			}
		}
		// a retry of the same sale starts from a fresh intent
		_ = r.pay("evt-1", ref, 500, "GBP")
		if r.count("POST /payment-intents") != 2 {
			t.Fatalf("%s: the retry needs a new intent, got %v", ref, r.f.reqs)
		}
	}
}

func TestLostSessionCreateReplyAdoptsTheSessionDojoHolds(t *testing.T) {
	r := newRig(t)
	r.b.lose, r.b.loseN = "session_create", 1
	o := r.pay("evt-1", refOK, 700, "GBP")
	if !o.approved {
		t.Fatalf("the session exists at Dojo: it must be found and followed, got %+v", o)
	}
	if r.count("POST /terminal-sessions") != 1 {
		t.Fatalf("a lost reply must never start a second session, got %v", r.f.reqs)
	}
}

func TestLostIntentCreateReplyIsRepeatedWithTheSameKey(t *testing.T) {
	for _, noIdemp := range []bool{false, true} {
		r := newRig(t)
		r.f.noIdemp = noIdemp
		r.b.lose, r.b.loseN = "intent_create", 1
		if o := r.pay("evt-1", refOK, 700, "GBP"); !o.approved {
			t.Fatalf("noIdemp=%v: want approved, got %+v", noIdemp, o)
		}
		if r.count("POST /terminal-sessions") != 1 {
			t.Fatalf("noIdemp=%v: money moves only on a session, got %v", noIdemp, r.f.reqs)
		}
		if len(r.b.keys) != 2 || r.b.keys[0] != r.b.keys[1] {
			t.Fatalf("the repeat must carry the SAME idempotency key, got %v", r.b.keys)
		}
	}
}

func TestBrokerDownAndCoreOfflineAreUnknownNeverDeclined(t *testing.T) {
	r := newRig(t)
	r.b.down = true
	if o := r.pay("evt-1", refOK, 500, "GBP"); o.approved || o.reason != declineUnknown {
		t.Fatalf("want outcome_unknown, got %+v", o)
	}
	if brokerDecline("offline") != declineUnknown || brokerDecline("failed") != declineUnknown || brokerDecline("http_502") != declineUnknown {
		t.Fatal("a lost reply is never a decline")
	}
}

func TestRefusalsMakeNoCharge(t *testing.T) {
	r := newRig(t)
	cases := []struct {
		name, ev, reader, cur string
		amt                   int64
		want                  string
	}{
		{"zero", "e", refOK, "GBP", 0, declineInvalidAmt},
		{"currency", "e", refOK, "", 100, declineCurrency},
		{"jpy", "e", refOK, "JPY", 100, declineCurrency},
		{"no reader", "e", "", "GBP", 100, declineNoReader},
		{"bad reader", "e", "rd_x", "GBP", 100, declineInvalidReader},
		{"no event", "", refOK, "GBP", 100, "terminal_start_failed"},
	}
	for _, c := range cases {
		if o := r.pay(c.ev, c.reader, c.amt, c.cur); o.approved || o.reason != c.want {
			t.Errorf("%s: want %s, got %+v", c.name, c.want, o)
		}
	}
	if len(r.f.reqs) != 0 {
		t.Fatalf("nothing may reach Dojo, got %v", r.f.reqs)
	}
}

func TestBindingMismatchAndBadKeyAreRefusalsNothingCharged(t *testing.T) {
	r := newRig(t)
	c := &charger{b: r.b, clk: r.clk, st: r.st, opts: r.opts, start: t0, req: request{Event: "e", Reader: refOK, Amount: 500, Currency: "GBP"}}
	r.b.bindAuthorize(400, "GBP") // core is charging another amount
	if o := c.run(); o.approved || o.reason != declineInvalidAmt || len(r.f.reqs) != 0 {
		t.Fatalf("a binding mismatch is refused before Dojo, got %+v %v", o, r.f.reqs)
	}
	r2 := newRig(t)
	r2.f.denyAll = 401
	if o := r2.pay("e", refOK, 500, "GBP"); o.approved || o.reason != declineAuthFailed {
		t.Fatalf("a wrong key is dojo_auth_failed, got %+v", o)
	}
}

func TestShortCaptureIsPendingNotApproved(t *testing.T) {
	r := newRig(t)
	r.f.short = 100
	if o := r.pay("e", refOK, 1000, "GBP"); o.approved || o.reason != declineUnknown {
		t.Fatalf("less captured than sold is never approved nor declined, got %+v", o)
	}
}

func TestSecondTapAfterApprovalSettlesTheSameSale(t *testing.T) {
	r := newRig(t)
	a := r.pay("evt-1", refOK, 900, "GBP")
	b := r.pay("evt-1", refOK, 900, "GBP")
	if !a.approved || !b.approved || a.ref != b.ref {
		t.Fatalf("same event, same payment: %+v %+v", a, b)
	}
	if r.count("POST /terminal-sessions") != 1 || r.count("POST /payment-intents") != 1 {
		t.Fatalf("no second charge, got %v", r.f.reqs)
	}
}

// Finished records are cleaned up, an unresolved one never is.
func TestOldFinishedRecordsAreCleanedUpAndOpenOnesStay(t *testing.T) {
	r := newRig(t)
	if o := r.pay("open", refExp, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("setup: %+v", o)
	}
	for i := range 900 {
		r.clk.t = r.clk.t.Add(time.Hour)
		ev := fmt.Sprintf("evt-%d", i)
		prune(r.st, "at-", r.clk.now(), attemptKeep)
		_ = saveAttempt(r.st, r.clk, attempt{Event: ev, Done: true})
	}
	n := 0
	for name := range r.st.m {
		if strings.HasPrefix(name, "at-") {
			n++
		}
	}
	if n > pruneAbove+pruneReads {
		t.Errorf("%d records kept", n)
	}
	if _, found, _ := loadAttempt(r.st, "open"); !found {
		t.Error("the unresolved sale lost its record")
	}
}

func TestNeverLogsAnIdOrTheKey(t *testing.T) {
	r := newRig(t)
	for i, ref := range []string{refOK, refDec, refExp} {
		logOutcome(r.pay("evt-"+string(rune('1'+i)), ref, 100, "GBP"), 100, "GBP")
	}
	rid := r.f.order[0]
	for _, l := range r.log {
		for _, bad := range []string{"pi_sandbox", "ts_sandbox", "tm_sandbox", keyTest, rid, "Basic", "AUTH01", "4242"} {
			if strings.Contains(l, bad) {
				t.Fatalf("log line leaks %q: %q", bad, l)
			}
		}
	}
	if len(r.log) == 0 {
		t.Fatal("expected some log lines")
	}
}

type slowBroker struct {
	inner brokerAPI
	clk   *fakeClock
	d     time.Duration
	calls int
}

func (s *slowBroker) providerCall(p, op string, in []byte) ([]byte, int32) {
	s.calls++
	s.clk.t = s.clk.t.Add(s.d)
	return s.inner.providerCall(p, op, in)
}

func TestNoRelayCallIsStartedWithoutTimeForAWholeCall(t *testing.T) {
	r := newRig(t)
	sb := &slowBroker{inner: r.b, clk: r.clk, d: 9 * time.Second}
	r.b.bindAuthorize(500, "GBP")
	c := &charger{b: sb, clk: r.clk, st: r.st, opts: r.opts, start: t0, req: request{Event: "e", Reader: refOK, Amount: 500, Currency: "GBP"}}
	o := c.run()
	if o.approved || o.reason != declineUnknown {
		t.Fatalf("out of time is unknown, got %+v", o)
	}
	if over := r.clk.now().Sub(t0); over > planFor(0).gate {
		t.Fatalf("a call ran past the till's gate: %v", over)
	}
}

// ---- refunds ----

func refundEv(id string, p eventPayload) event {
	return event{ID: id, Type: "payment.dojo.refund", Payload: p}
}

func (r *rig) sell(event string, amount int64) string {
	o := r.pay(event, refOK, amount, "GBP")
	if !o.approved {
		panic("sale failed")
	}
	return o.ref
}

func TestRefundSingleLegAndReplayIsIdempotent(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	r.b.bindRefund(1000, pi)
	ev := refundEv("rf-1", eventPayload{Amount: 400, Currency: "GBP", TransactionRef: pi,
		OriginalPayments: []origPayment{{TransactionRef: pi, Amount: 1000}}})
	ref, reason := refundMain(r.b, r.clk, r.st, ev)
	if reason != "" || ref == "" {
		t.Fatalf("refund: %q %q", ref, reason)
	}
	if ref2, reason := refundMain(r.b, r.clk, r.st, ev); reason != "" || ref2 != ref {
		t.Fatalf("replay of the same event must give the same refund: %q %q", ref2, reason)
	}
	if in := r.f.intents[pi]; in.Refunded != 400 {
		t.Fatalf("refunded once, got %d", in.Refunded)
	}
}

func TestRefundOverAmountDeclinesBeforeAnyCall(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	before := len(r.f.reqs)
	r.b.bindRefund(5000, pi)
	ev := refundEv("rf", eventPayload{Amount: 1001, Currency: "GBP",
		OriginalPayments: []origPayment{{TransactionRef: pi, Amount: 1000}}})
	if _, reason := refundMain(r.b, r.clk, r.st, ev); reason != declineBadRefundAmt {
		t.Fatalf("want invalid_refund_amount, got %q", reason)
	}
	if len(r.f.reqs) != before {
		t.Fatal("no Dojo call may be made")
	}
}

func TestRefundChecksWhatIsLeftOnTheIntentBeforeSending(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 1000)
	r.b.bindRefund(1000, pi)
	mk := func(id string, amt int64) event {
		return refundEv(id, eventPayload{Amount: amt, Currency: "GBP",
			OriginalPayments: []origPayment{{TransactionRef: pi, Amount: 1000}}})
	}
	if _, reason := refundMain(r.b, r.clk, r.st, mk("a", 700)); reason != "" {
		t.Fatal(reason)
	}
	posts := r.count("POST /payment-intents/")
	if _, reason := refundMain(r.b, r.clk, r.st, mk("b", 400)); reason != declineBadRefundAmt {
		t.Fatalf("only 300 is left: want invalid_refund_amount, got %q", reason)
	}
	if r.count("POST /payment-intents/") != posts {
		t.Fatal("the over-refund must never be sent")
	}
	if _, reason := refundMain(r.b, r.clk, r.st, mk("c", 300)); reason != "" {
		t.Fatalf("the rest can be refunded: %q", reason)
	}
}

func TestRefundEveryLegValidatedBeforeTheFirstRefundIsSent(t *testing.T) {
	r := newRig(t)
	p1 := r.sell("s1", 600)
	p2 := r.sell("s2", 400)
	r.b.bindRefund(1000, "*")
	a, b := int64(500), int64(450) // the second leg is more than it paid
	ev := refundEv("rf", eventPayload{Amount: 950, Currency: "GBP", OriginalPayments: []origPayment{
		{TransactionRef: p1, Amount: 600, RefundAmount: &a}, {TransactionRef: p2, Amount: 400, RefundAmount: &b}}})
	if _, reason := refundMain(r.b, r.clk, r.st, ev); reason != declineBadRefundAmt {
		t.Fatalf("want invalid_refund_amount, got %q", reason)
	}
	if r.count("POST /payment-intents/") != 0 {
		t.Fatal("no leg may be refunded when one is invalid")
	}
	b = 400
	ev = refundEv("rf2", eventPayload{Amount: 900, Currency: "GBP", OriginalPayments: []origPayment{
		{TransactionRef: p1, Amount: 600, RefundAmount: &a}, {TransactionRef: p2, Amount: 400, RefundAmount: &b}}})
	if _, reason := refundMain(r.b, r.clk, r.st, ev); reason != "" {
		t.Fatal(reason)
	}
	if r.f.intents[p1].Refunded != 500 || r.f.intents[p2].Refunded != 400 {
		t.Fatal("both legs refunded")
	}
}

func TestRefundNeverGuessesTheOriginalAndForeignIsRefused(t *testing.T) {
	r := newRig(t)
	p1 := r.sell("s1", 600)
	p2 := r.sell("s2", 400)
	r.b.bindRefund(1000, "*")
	ev := refundEv("rf", eventPayload{Amount: 100, Currency: "GBP", OriginalPayments: []origPayment{
		{TransactionRef: p1, Amount: 600}, {TransactionRef: p2, Amount: 400}}})
	if _, reason := refundMain(r.b, r.clk, r.st, ev); reason != declineUnknownOrig {
		t.Fatalf("several legs and no split: never pick one, got %q", reason)
	}
	r.b.bindRefund(1000, p2) // core: this dispatch is for another payment
	ev = refundEv("rf2", eventPayload{Amount: 100, Currency: "GBP", TransactionRef: p1,
		OriginalPayments: []origPayment{{TransactionRef: p1, Amount: 600}}})
	if _, reason := refundMain(r.b, r.clk, r.st, ev); reason == "" {
		t.Fatal("a refund of a payment that is not the tender's own must be refused")
	}
	if r.f.intents[p1].Refunded != 0 {
		t.Fatal("nothing refunded")
	}
}

func TestRefundUnknownIntentAndLostReply(t *testing.T) {
	r := newRig(t)
	r.b.bindRefund(1000, "*")
	ev := refundEv("rf", eventPayload{Amount: 100, Currency: "GBP", TransactionRef: "pi_sandbox_nope",
		OriginalPayments: []origPayment{{TransactionRef: "pi_sandbox_nope", Amount: 500}}})
	if _, reason := refundMain(r.b, r.clk, r.st, ev); reason != declineRefundDenied {
		t.Fatalf("an intent Dojo does not know is not refundable, got %q", reason)
	}
	pi := r.sell("s1", 500)
	r.b.bindRefund(500, pi)
	ev = refundEv("rf2", eventPayload{Amount: 200, Currency: "GBP", TransactionRef: pi,
		OriginalPayments: []origPayment{{TransactionRef: pi, Amount: 500}}})
	r.b.lose, r.b.loseN = "refund", 1
	if _, reason := refundMain(r.b, r.clk, r.st, ev); reason != declineUnknown {
		t.Fatalf("a lost refund reply is unknown, got %q", reason)
	}
	if _, reason := refundMain(r.b, r.clk, r.st, ev); reason != declineUnknown {
		t.Fatalf("the money shows: the repeat is not sent, a manager closes it: %q", reason)
	}
	if r.f.intents[pi].Refunded != 200 {
		t.Fatalf("refunded exactly once, got %d", r.f.intents[pi].Refunded)
	}
}

func TestRefundCurrencyMustMatchTheIntent(t *testing.T) {
	r := newRig(t)
	pi := r.sell("s1", 500)
	r.b.bindRefund(500, pi)
	ev := refundEv("rf", eventPayload{Amount: 100, Currency: "EUR", TransactionRef: pi,
		OriginalPayments: []origPayment{{TransactionRef: pi, Amount: 500}}})
	if _, reason := refundMain(r.b, r.clk, r.st, ev); reason != declineBadRefundAmt {
		t.Fatalf("got %q", reason)
	}
}

func TestRefundWordsAndRefusals(t *testing.T) {
	for code, want := range map[string]string{
		"refund_denied": declineRefundDenied, "not_refundable": declineRefundDenied, "foreign_payment": declineRefundDenied,
		"no_dispatch": declineRefundDenied, "invalid_amount": declineBadRefundAmt, "unauthorized": declineAuthFailed,
		"offline": declineUnknown, "http_500": declineUnknown, "weird": declineUnknown,
	} {
		if got := refundDecline(code); got != want {
			t.Errorf("%s: want %s got %s", code, want, got)
		}
	}
}

// ---- readers ----

func (r *rig) readers(op string, refs ...string) map[string]any {
	var out map[string]any
	if err := json.Unmarshal(readersAnswer(r.b, false, eventPayload{Op: op, Readers: refs}), &out); err != nil {
		panic(err)
	}
	return out
}

func TestReadersStateFromDojosTerminalStatus(t *testing.T) {
	r := newRig(t)
	got := map[string]string{}
	for _, it := range r.readers("state", refOK, refHang, refOff, refGone, "rd_x")["readers"].([]any) {
		m := it.(map[string]any)
		got[m["reader_id"].(string)] = m["state"].(string)
	}
	want := map[string]string{refOK: "ready", refHang: "busy", refOff: "offline", refGone: "unknown", "rd_x": "unknown"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: want %s got %s", k, v, got[k])
		}
	}
	if r.count("GET /terminals") != 1 {
		t.Fatalf("one list call for all readers, got %v", r.f.reqs)
	}
}

func TestReadersListKeepsOnlyIdAndLabelNeverTheTID(t *testing.T) {
	r := newRig(t)
	raw := string(readersAnswer(r.b, false, eventPayload{Op: "list"}))
	if strings.Contains(raw, "990000") || strings.Contains(raw, "tm_sandbox") {
		t.Fatalf("no TID and no raw terminal id in the answer: %s", raw)
	}
	var out struct {
		Readers []listedReader `json:"readers"`
	}
	if json.Unmarshal([]byte(raw), &out) != nil || len(out.Readers) != 7 {
		t.Fatalf("want 7 machines, got %s", raw)
	}
	if out.Readers[0].ReaderID != refOK || out.Readers[0].State != "ready" || !strings.HasPrefix(out.Readers[0].Label, "Dojo card machine") {
		t.Fatalf("first row: %+v", out.Readers[0])
	}
}

func TestReadersNotConnectedAndUnknownOp(t *testing.T) {
	r := newRig(t)
	r.b.connect = false
	if got := r.readers("state", refOK)["readers"].([]any)[0].(map[string]any); got["state"] != "needs_setup" {
		t.Fatalf("not connected = needs_setup, got %v", got)
	}
	if out := r.readers("list"); out["error"] != "not_configured" {
		t.Fatalf("list says why: %v", out)
	}
	if out := r.readers("nope"); len(out["readers"].([]any)) != 0 {
		t.Fatal("unknown op = empty list")
	}
}

func TestReaderRefRoundTripAndRefusals(t *testing.T) {
	for _, id := range []string{"tm_65a7e8c0bee9b6390862337c", "tm_sandbox_65c5fe8a104a1222b2d8b968"} {
		ref, ok := readerRef(id)
		if !ok || !validRegistryID(ref) {
			t.Fatalf("%s -> %q %v", id, ref, ok)
		}
		if back, ok := dojoTerminal(ref); !ok || back != id {
			t.Fatalf("round trip %s -> %s -> %s", id, ref, back)
		}
	}
	for _, id := range []string{"", "x", "tm_", "tm_z-z", "tm_sandbox_", "tm_65a7e8c0bee9b6390862337c/../x", "TM_65a7e8c0bee9b6390862337c", "tm_" + strings.Repeat("a", 65)} {
		if _, ok := readerRef(id); ok {
			t.Errorf("%q must not be carried", id)
		}
	}
	for _, ref := range []string{"", "tu_65a7", "dt_x-z", "ds_", "dt_" + strings.Repeat("a", 65)} {
		if _, ok := dojoTerminal(ref); ok {
			t.Errorf("%q is not a Dojo reader ref", ref)
		}
	}
}

// ---- manifest ----

func TestManifestDeclaresGBRelayCustodyAndOnlyTheOpsTheCodeUses(t *testing.T) {
	raw, _ := os.ReadFile("../manifest.json")
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"countries", "markets"} {
		l, _ := m[k].([]any)
		if len(l) != 1 || l[0] != "GB" {
			t.Errorf("%s must be GB only until the owner opens another country, got %v", k, l)
		}
	}
	if s := string(raw); regexp.MustCompile(`sk_(sandbox|prod)_[A-Za-z0-9]{8,}`).MatchString(s) || strings.Contains(strings.ToLower(s), "apikey") {
		t.Error("no key in the manifest")
	}
	conn := m["connect"].(map[string]any)
	if conn["flow"] != "api_key" || conn["custody"] != "relay" {
		t.Errorf("connect: %v", conn)
	}
	entry := m["entries"].([]any)[0].(map[string]any)["config"].(map[string]any)["connect"].(map[string]any)
	rr := entry["relay_refund"].(map[string]any)
	if entry["custody"] != "relay" || rr["op"] != opRefund || rr["ref"] != "/params/id" {
		t.Errorf("entry connect: %v", entry)
	}
	used := []string{opTerminalsList, opIntentCreate, opIntentGet, opIntentCancel, opSessionCreate, opSessionGet, opSessionCancel, opRefund,
		opSignature, opCapture, opReversal, opIntentCreateTips, opIntentCreateHold}
	relay := conn["relay"].(map[string]any)
	if len(relay) != len(used) {
		t.Errorf("manifest lists %d ops, code uses %d (least privilege: list only what is used)", len(relay), len(used))
	}
	for _, op := range used {
		if relay[op] == nil {
			t.Errorf("op %s used by the code is not in the manifest", op)
		}
	}
}

// ADR-0273: my.'s Payments page reads the provider's kind from the signed
// manifest's connect block (closed list), never from code or tags.
func TestManifestDeclaresItsPaymentKindForMy(t *testing.T) {
	raw, _ := os.ReadFile("../manifest.json")
	var m struct {
		Connect struct {
			Kind string `json:"kind"`
		} `json:"connect"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m.Connect.Kind != "card_reader" {
		t.Errorf("connect.kind = %q, want card_reader (Dojo Pay at Counter drives card machines)", m.Connect.Kind)
	}
}

func TestManifestFixedHeadersAreAVersionOnly(t *testing.T) {
	m := loadManifest(t)
	if m.Connect.Headers["version"] != apiVersion || len(m.Connect.Headers) != 1 {
		t.Fatalf("headers: %v", m.Connect.Headers)
	}
}

func TestMaskAndScrub(t *testing.T) {
	if maskRef("pi_sandbox_abcdef123456") != "...3456" || maskRef("abc") != "***" {
		t.Fatal("maskRef")
	}
	if got := scrubRefs("Invalid request for payment with id pi_sandbox_EaaC8tw2fUKVVoSUt5JgJQ"); strings.Contains(got, "EaaC8tw2") {
		t.Fatalf("scrub: %s", got)
	}
}

func loadLocale(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile("../locales/en.json")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// ---- double-charge paths (Fable review 2026-12-21, S12-S15) ----

// S12: the session-create reply is lost and the intent cannot be read. Dojo may
// hold a live session, so the answer is outcome_unknown (never terminal_busy,
// never a repeat that Dojo refuses because of our own session), the intent is
// kept, and the next tap adopts that session instead of charging again.
func TestLostSessionReplyAndUnreadableIntentIsUnknownAndTheNextTapAdopts(t *testing.T) {
	r := newRig(t)
	r.b.lose, r.b.loseN = "session_create", 1
	r.b.drop = map[string]int{"intent_get": 1}
	if o := r.pay("evt-1", refOK, 700, "GBP"); o.approved || o.reason != declineUnknown {
		t.Fatalf("a session may be live at Dojo: want outcome_unknown, got %+v", o)
	}
	o := r.pay("evt-1", refOK, 700, "GBP")
	if !o.approved {
		t.Fatalf("the next tap must adopt the session Dojo holds, got %+v", o)
	}
	if r.count("POST /terminal-sessions") > 1 || r.count("POST /payment-intents") != 1 {
		t.Fatalf("one intent and one session only (a second would be a second charge), got %v", r.f.reqs)
	}
	for _, in := range r.f.intents {
		if in.Status == "Canceled" {
			t.Fatal("the intent of a session that may be live must never be cancelled")
		}
	}
}

func TestManyDeclinesOfOneSaleStayDeclinesAndMoveToAFreshIntent(t *testing.T) {
	r := newRig(t)
	for i := 0; i < maxOld+3; i++ {
		if o := r.pay("evt-1", refDec, 500, "GBP"); o.approved || o.reason != declineCardDeclined {
			t.Fatalf("try %d: want card_declined, got %+v", i, o)
		}
	}
	if n := r.count("POST /payment-intents"); n != 2 {
		t.Fatalf("one intent per %d tries, want 2 intents, got %d", maxOld+1, n)
	}
}

// S13: on a reused intent the session history also holds the earlier declined
// session. After a lost create reply the plugin must adopt only a session of
// THIS try, whatever order Dojo lists them in [U], and never the old one.
func TestLostSessionReplyOnAReusedIntentNeverAdoptsTheOldDeclinedSession(t *testing.T) {
	t.Run("new session listed first", func(t *testing.T) {
		r := newRig(t)
		if o := r.pay("evt-1", refDec, 500, "GBP"); o.reason != declineCardDeclined {
			t.Fatalf("setup: %+v", o)
		}
		r.f.newestFirst = true
		r.f.nextScript = []string{"Initiated", "Initiated", "Captured"}
		r.b.lose, r.b.loseN = "session_create", 1
		if o := r.pay("evt-1", refDec, 500, "GBP"); !o.approved {
			t.Fatalf("the new session captured: want approved, got %+v", o)
		}
	})
	t.Run("create never reached Dojo", func(t *testing.T) {
		r := newRig(t)
		if o := r.pay("evt-1", refDec, 500, "GBP"); o.reason != declineCardDeclined {
			t.Fatalf("setup: %+v", o)
		}
		r.f.nextScript = []string{"Initiated", "Initiated", "Captured"}
		r.b.drop = map[string]int{"session_create": 1}
		o := r.pay("evt-1", refDec, 500, "GBP")
		if !o.approved || r.count("POST /terminal-sessions") != 2 {
			t.Fatalf("no session of this try exists: one repeat, then approved; got %+v %v", o, r.f.reqs)
		}
	})
}

// S14: a reused intent must still be for THIS amount and currency, and only an
// intent that holds exactly the sale amount is approved.
func TestReusedIntentMustMatchTheAmountAndSettleNeedsTheExactAmount(t *testing.T) {
	t.Run("basket lowered between taps", func(t *testing.T) {
		r := newRig(t)
		if o := r.pay("evt-1", refDec, 500, "GBP"); o.reason != declineCardDeclined {
			t.Fatalf("setup: %+v", o)
		}
		var old string
		for id := range r.f.intents {
			old = id
		}
		o := r.pay("evt-1", refOK, 400, "GBP")
		if !o.approved || r.f.intents[o.ref] == nil || r.f.intents[o.ref].Amount != 400 {
			t.Fatalf("the customer must be charged 400, not the old 500: %+v", o)
		}
		if r.f.intents[old].Status != "Canceled" {
			t.Fatalf("the 500 intent must be cancelled, is %s", r.f.intents[old].Status)
		}
	})
	t.Run("more captured than sold", func(t *testing.T) {
		r := newRig(t)
		r.f.short = -100
		if o := r.pay("evt-1", refOK, 1000, "GBP"); o.approved || o.reason != declineUnknown {
			t.Fatalf("1100 captured for a 1000 sale is never approved: got %+v", o)
		}
	})
	t.Run("intent neither open nor captured", func(t *testing.T) {
		r := newRig(t)
		if o := r.pay("evt-1", refDec, 500, "GBP"); o.reason != declineCardDeclined {
			t.Fatalf("setup: %+v", o)
		}
		for _, in := range r.f.intents {
			in.Status = "Authorized" // money may be held
		}
		before := len(r.f.reqs)
		if o := r.pay("evt-1", refOK, 500, "GBP"); o.approved || o.reason != declineUnknown {
			t.Fatalf("an Authorized intent is outcome_unknown, got %+v", o)
		}
		for _, q := range r.f.reqs[before:] {
			if strings.HasPrefix(q, "POST ") {
				t.Fatalf("no new intent or session behind the cashier: %v", r.f.reqs[before:])
			}
		}
	})
}

// S15: an unresolved sale (outcome_unknown) must keep its record however many
// other sales follow, or its next tap starts from zero and may charge twice
// (whether Dojo honours idempotencyKey on intent create is [U]).
func TestUnresolvedSaleKeepsItsRecordAfterManyOtherSales(t *testing.T) {
	for _, noIdemp := range []bool{false, true} {
		r := newRig(t)
		r.f.noIdemp = noIdemp
		ev := "evt-unknown-0000000000000000000000000000000000000000000000000000"
		if o := r.pay(ev, refExp, 500, "GBP"); o.reason != declineUnknown {
			t.Fatalf("setup: %+v", o)
		}
		const others = 150
		for i := 0; i < others; i++ {
			r.clk.t = r.clk.t.Add(time.Minute)
			if o := r.pay(fmt.Sprintf("evt-%060d", i), refOK, 100, "GBP"); !o.approved {
				t.Fatalf("sale %d: %+v", i, o)
			}
		}
		if o := r.pay(ev, refExp, 500, "GBP"); o.approved || o.reason != declineUnknown {
			t.Fatalf("noIdemp=%v: the unresolved sale stays unknown, got %+v", noIdemp, o)
		}
		if n := r.count("POST /payment-intents"); n != others+1 {
			t.Fatalf("noIdemp=%v: no second intent for the unresolved sale, got %d intents", noIdemp, n)
		}
		if n := r.count("POST /terminal-sessions"); n != others+1 {
			t.Fatalf("noIdemp=%v: no second session for the unresolved sale, got %d sessions", noIdemp, n)
		}
	}
}

// S16: the Dojo key is pasted on my.'s Payments page (ADR-0273), not under
// Integrations. Every shop text that sends the owner there names Payments.
func TestShopTextNamesMyPaymentsPage(t *testing.T) {
	raw, _ := os.ReadFile("../manifest.json")
	var m struct {
		Description string `json:"description"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	l := loadLocale(t)
	texts := map[string]string{"manifest description": m.Description,
		"connect.intro": l["payment_dojo.connect.intro"], "connect.lost": l["payment_dojo.connect.lost"]}
	for name, s := range texts {
		if strings.Contains(s, "Integrations") || !strings.Contains(s, "Payments") {
			t.Errorf("%s must send the owner to Payments in my.universaltill.com: %q", name, s)
		}
	}
}

// Nit 13: the plugin is GB only, so it charges GBP only; its declared locale is
// the British English its one locale file holds; its scripts describe this
// plugin (a wasm Dojo plugin), not the SumUp or asset-only template.
func TestGBOnlyCurrencyLocaleAndScriptWording(t *testing.T) {
	r := newRig(t)
	if o := r.pay("e", refOK, 100, "EUR"); o.approved || o.reason != declineCurrency || len(r.f.reqs) != 0 {
		t.Errorf("EUR on a GB-only plugin: want currency_unsupported before any call, got %+v %v", o, r.f.reqs)
	}
	raw, _ := os.ReadFile("../manifest.json")
	var m struct {
		Locales []string `json:"locales"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Locales) != 1 || m.Locales[0] != "en-GB" {
		t.Errorf("locales = %v, want [en-GB] (GB only, British English text)", m.Locales)
	}
	for _, loc := range m.Locales {
		if _, err := os.Stat("../locales/" + strings.SplitN(loc, "-", 2)[0] + ".json"); err != nil {
			t.Errorf("declared locale %s has no locales/<language>.json file", loc)
		}
	}
	for file, bad := range map[string]string{"publish.sh": "SumUp", "package.sh": "sset-only", "validate.sh": "sset-only"} {
		b, err := os.ReadFile("../scripts/" + file)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), bad) {
			t.Errorf("scripts/%s still says %q", file, bad)
		}
	}
}

func loadSettings(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile("../manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Settings []struct {
			Key     string `json:"key"`
			Default string `json:"default_value"`
		} `json:"settings"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, s := range m.Settings {
		out[s.Key] = s.Default
	}
	return out
}
