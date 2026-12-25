package main

// payment.dojo.refund (payment-provider-contract.md, "Finding the original
// payment"). A refund goes by transaction_ref, which for Dojo is the PAYMENT
// INTENT id: POST /payment-intents/{id}/refunds with an idempotencyKey header
// (documented, required, unique per new refund). The reader an original leg was
// paid on is context only. EVERY leg is checked against the intent (it must be
// Captured, same currency, enough left after earlier refunds) before the first
// refund is sent (ADR-0196). One record per refund (refundstore.go) is written
// and read back before Dojo is asked.

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	maxLegs              = 16
	declineUnknownOrig   = "unknown_original_payment"
	declineTooManyLegs   = "too_many_original_payments"
	declineBadRefundAmt  = "invalid_refund_amount"
	declineRefundPart    = "refund_partial"
	declineRefundDenied  = "refund_denied"
	declineNotSent       = "refund_not_sent"
	declineInvalidReader = "invalid_reader"
)

type refundLeg struct {
	ref    string
	amount int64
}

// planLegs decides what to refund. reason != "" means decline, no call made.
func planLegs(p eventPayload) ([]refundLeg, string) {
	if p.Amount <= 0 {
		return nil, declineBadRefundAmt
	}
	legs := p.OriginalPayments
	if len(legs) > maxLegs {
		return nil, declineTooManyLegs
	}
	split := false
	for _, l := range legs {
		if l.RefundAmount != nil {
			split = true
		}
	}
	if split { // core's split: refund exactly that per leg, never pick a leg
		var plan []refundLeg
		var sum int64
		for _, l := range legs {
			if l.RefundAmount == nil {
				continue
			}
			ra := *l.RefundAmount
			if !idRe.MatchString(l.TransactionRef) {
				return nil, declineUnknownOrig
			}
			if ra <= 0 || ra > l.Amount+l.TipAmount {
				return nil, declineBadRefundAmt
			}
			if slices.ContainsFunc(plan, func(have refundLeg) bool { return have.ref == l.TransactionRef }) {
				return nil, declineUnknownOrig // both parts would carry one key: Dojo would pay only one
			}
			sum += ra
			plan = append(plan, refundLeg{l.TransactionRef, ra})
		}
		if sum != p.Amount {
			return nil, declineBadRefundAmt
		}
		return plan, ""
	}
	ref := ""
	switch {
	case len(legs) == 1:
		ref = legs[0].TransactionRef
		if p.Amount > legs[0].Amount+legs[0].TipAmount {
			return nil, declineBadRefundAmt
		}
	default: // none, or several and no split: never guess by amount or time
		ref = p.TransactionRef
		if len(legs) > 1 {
			return nil, declineUnknownOrig
		}
	}
	if !idRe.MatchString(ref) {
		return nil, declineUnknownOrig
	}
	return []refundLeg{{ref, p.Amount}}, ""
}

const (
	refundGate = 29 * time.Second // the till stops a refund at 30 s
	// callAlive: a plugin call lives 30 s at most. A record touched later than
	// this may belong to a call that is running now.
	callAlive = 90 * time.Second
)

func refundKey(event, ref string, amount int64) string {
	return idemKey("refund", event, ref, strconv.FormatInt(amount, 10))
}

type refunder struct {
	b     brokerAPI
	clk   clock
	st    blobStore
	start time.Time
	rec   refundRecord
	p     eventPayload
}

func (f *refunder) canCall() bool { return f.clk.now().Sub(f.start)+relayCallMax <= refundGate }
func (f *refunder) save() error   { return saveRefund(f.st, f.clk, f.rec) }

// refundMain runs one refund: "" = done, else the decline code. Only a code
// that proves "no money moved" is a refusal; the rest is outcome_unknown, or
// refund_partial when an earlier leg went through.
func refundMain(b brokerAPI, clk clock, st blobStore, ev event) (ref, reason string) {
	f := &refunder{b: b, clk: clk, st: st, start: clk.now(), p: ev.Payload}
	if ev.ID == "" {
		return "", declineNotSent // no record and no key could be tied to it
	}
	rec, found, err := loadRefund(st, ev.ID)
	if err != nil {
		logf("dojo: refund: %v", err)
		return "", declineUnknown // it may have been sent: we cannot see it
	}
	applyRefunded(st, clk, ev.ID, ev.Payload.ClosedRefunds)
	legs, why := planLegs(ev.Payload)
	owed := false // an earlier call of this refund may have moved money the till does not know of
	for _, l := range rec.Legs {
		owed = owed || l.State == legSent || l.State == legTaken || l.State == legDone || l.Heir && l.State == legPrepared
	}
	if owed && (why != "" || !samePlan(rec.Legs, legs)) {
		return "", declineUnknown // a refusal of the repeat says nothing about the first call
	}
	if why != "" {
		return "", why
	}
	if !found || !owed {
		f.rec = refundRecord{ID: ev.ID}
		for _, l := range legs {
			f.rec.Legs = append(f.rec.Legs, legRecord{Ref: l.ref, Amount: l.amount, Key: refundKey(ev.ID, l.ref, l.amount)})
		}
	} else {
		f.rec = rec
	}
	if f.rec.Sale == "" {
		f.rec.Sale = ev.Payload.OriginalSaleID
	}
	if !found {
		prune(st, "rf-", clk.now(), refundKeep)
	}
	return f.run(owed)
}

func samePlan(have []legRecord, want []refundLeg) bool {
	return slices.EqualFunc(have, want, func(h legRecord, w refundLeg) bool { return h.Ref == w.ref && h.Amount == w.amount })
}

func (f *refunder) run(owed bool) (string, string) {
	fresh := func(l legRecord) bool {
		return l.State == "" || l.State == legVoid || l.State == legPrepared && !l.Heir
	}
	// 0. A refund that a manager closed as not refunded: ask Dojo first. A
	// repeat of a finished refund sends nothing, so it needs no answer.
	if slices.ContainsFunc(f.rec.Legs, func(l legRecord) bool { return l.State != legDone }) && !f.closedNotMade() {
		return "", f.refusal(declineNotSent, owed)
	}
	// 1. Look at every leg before anything is sent (ADR-0196).
	for i := range f.rec.Legs {
		l := &f.rec.Legs[i]
		if !fresh(*l) {
			continue
		}
		if why := f.check(l); why != "" {
			return "", f.refusal(why, owed)
		}
	}
	// 2. Write it down, read it back, and look again for another refund of
	// the same payment that is running now.
	for i := range f.rec.Legs {
		if l := &f.rec.Legs[i]; fresh(*l) {
			l.State, l.Last = legPrepared, f.clk.now().Unix()
		}
	}
	if f.save() != nil {
		return "", f.refusal(declineNotSent, owed)
	}
	if slices.ContainsFunc(f.rec.Legs, func(l legRecord) bool { return l.State == legPrepared }) && !f.settleSale() {
		f.voidPrepared()
		return "", f.refusal(declineNotSent, owed)
	}
	for i := range f.rec.Legs {
		if f.rec.Legs[i].State != legPrepared {
			continue
		}
		if why := f.settleOthers(i); why != "" {
			f.voidPrepared()
			return "", f.refusal(why, owed || f.rec.Legs[i].Heir)
		}
	}
	// 3. Send.
	last := ""
	for i := range f.rec.Legs {
		if f.rec.Legs[i].State != legDone {
			if why := f.send(i); why != "" {
				f.voidPrepared()
				return "", f.refusal(why, owed)
			}
		}
		last = f.rec.Legs[i].ID
	}
	// Dojo's go-live checklist: read the intent after a refund. It cannot
	// change the answer: Dojo has confirmed the refund with an id.
	for _, l := range f.rec.Legs {
		if in, why := f.look(l.Ref); why == "" && in.Refunded < l.Base+l.Amount {
			logf("dojo: the refund does not show on the payment yet (%s)", maskRef(l.Ref))
		}
	}
	return truncate(last, maxRefLen), ""
}

// refusal is what the till may hear when a leg did not go through.
func (f *refunder) refusal(why string, owed bool) string {
	for _, l := range f.rec.Legs {
		if l.State == legDone {
			return declineRefundPart
		}
	}
	if owed {
		return declineUnknown
	}
	return why
}

// voidPrepared closes the legs that were written down but never sent.
func (f *refunder) voidPrepared() {
	for i := range f.rec.Legs {
		if l := &f.rec.Legs[i]; l.State == legPrepared && !l.Heir {
			l.State = legVoid
		}
	}
	_ = f.save() // not saved: a prepared leg is never taken for a sent one
}

// look reads the payment intent. why != "" when it cannot be read; nothing was sent.
func (f *refunder) look(ref string) (in intentState, why string) {
	if !f.canCall() {
		return in, declineNotSent
	}
	raw, ok := call(f.b, opIntentGet, map[string]string{"id": ref})
	if !ok {
		return in, declineNotSent
	}
	switch code := errCode(raw); code {
	case "":
	case "not_found":
		return in, declineRefundDenied // Dojo does not know this payment
	default:
		return in, notSentCode(code)
	}
	if json.Unmarshal(raw, &in) != nil || in.Status == "" {
		return in, declineNotSent
	}
	return in, ""
}

// check says whether a leg can be refunded, and notes what Dojo shows as
// refunded before it.
func (f *refunder) check(l *legRecord) string {
	in, why := f.look(l.Ref)
	if why != "" {
		return why
	}
	if in.Status != iCaptured && in.Status != iRefunded {
		return declineRefundDenied // Created, Authorized, Reversed or a new word
	}
	if f.p.Currency != "" && !strings.EqualFold(in.Currency, f.p.Currency) {
		return declineBadRefundAmt
	}
	l.Base = in.Refunded
	others, err := othersOn(f.st, l.Ref, f.rec.ID)
	if err != nil {
		return declineNotSent
	}
	if !in.RefKnown && slices.ContainsFunc(others, func(o otherLeg) bool { return o.State == legSent }) {
		logf("dojo: refund not sent: an older one is open and Dojo does not say how much of the payment went back (%s)", maskRef(l.Ref))
		return declineNotSent
	}
	if in.Status == iRefunded || l.Amount > in.taken()-in.Refunded {
		for _, o := range others {
			if o.State == legSent && in.Refunded > o.Base && f.booked(l.Ref) != in.Refunded {
				return declineNotSent // an open refund shows: do not say that this one is too large
			}
		}
		if in.Status == iRefunded {
			return declineRefundDenied
		}
		return declineBadRefundAmt
	}
	return ""
}

// taken is what the customer paid on the intent.
func (in intentState) taken() int64 {
	if len(in.Captures) > 0 { // a hold may be captured for less than it held
		var sum int64
		for _, c := range in.Captures {
			if c.Status == "Successful" {
				sum += c.Amount
			}
		}
		return sum
	}
	return max(in.Total, in.Amount+in.Tip)
}

// booked is what the till says it has booked as refunded on this payment; -1
// when it does not say.
func (f *refunder) booked(ref string) int64 {
	for _, o := range f.p.OriginalPayments {
		if o.TransactionRef == ref && o.RefundedAmount != nil && !f.p.Reversal {
			return *o.RefundedAmount
		}
	}
	return -1
}

// closedWait: a request sent less than this long ago may still arrive, or Dojo
// may not show it yet (Dojo does not say how soon a refund shows [U]).
const closedWait = 2 * time.Minute

// openWait is the same without a manager's decision (as in the Stripe plugin).
const openWait = 10 * time.Minute

// closedNotMade asks Dojo about every refund that a manager closed as "not
// refunded", on every call that carries it (contract: closed_refunds), before
// anything is sent. true: Dojo shows that none of them was made. Dojo has no
// list of refunds, only one total per payment, so money there that neither the
// till's booked refunds nor our other records explain counts as made.
func (f *refunder) closedNotMade() bool {
	asked := map[string]bool{}
	for _, c := range f.p.ClosedRefunds {
		if c.Decision != decidedNotRefunded || c.RefundID == "" || c.RefundID == f.rec.ID || asked[c.RefundID] {
			continue
		}
		asked[c.RefundID] = true
		if !f.notMade(c.RefundID) {
			logf("dojo: refund not sent: Dojo does not show that the refund closed as not refunded was not made")
			return false
		}
		endLegs(f.st, f.clk, c.RefundID, legVoid)
	}
	return true
}

func (f *refunder) notMade(id string) bool {
	old, _, err := loadRefund(f.st, id)
	if err != nil {
		return false
	}
	before := map[string]int64{} // per payment to look at: what Dojo showed before the old refund
	for i, l := range old.Legs {
		if l.open() && onItsWay(f.st, f.clk, otherLeg{id, i, l}, closedWait) {
			return false
		}
		before[l.Ref] = l.Base
	}
	if len(before) == 0 { // no record of it: any payment of the sale
		for _, l := range f.rec.Legs {
			before[l.Ref] = 0
		}
		for _, o := range f.p.OriginalPayments {
			if idRe.MatchString(o.TransactionRef) {
				before[o.TransactionRef] = 0
			}
		}
	}
	for ref, base := range before {
		in, why := f.look(ref)
		if why != "" {
			return false
		}
		others, err := othersOn(f.st, ref, id)
		if err != nil {
			return false
		}
		ours := int64(0) // includes this refund's own finished parts
		for _, o := range others {
			if o.State == legDone && o.ID != "" { // no id: a manager said so, Dojo did not
				ours += o.Amount
			}
		}
		explained := f.booked(ref)
		if explained < 0 {
			explained = base
		}
		if !in.RefKnown || in.Refunded > max(explained, ours) {
			return false
		}
	}
	return true
}

// settleOthers looks at open refunds of the same payment before leg i is sent:
//
//   - one that may be running now: this one is not sent;
//   - Dojo shows more money than before the open one: it was made. This one is
//     not sent and never answered from it, whatever the amounts, until the till
//     has booked everything Dojo shows;
//   - Dojo shows nothing new and the amount is the same: this leg takes over
//     its idempotency key, so together they pay once;
//   - nothing new and another amount: this one is sent once the other was tried
//     openWait ago (notMadeYet). Before that a manager decides (closed_refunds).
//
// At last: money that went back and that the till did not book (another till,
// Dojo's portal). If this refund could be that
// money, it is not sent.
func (f *refunder) settleOthers(i int) string {
	l := &f.rec.Legs[i]
	others, err := othersOn(f.st, l.Ref, f.rec.ID)
	if err != nil {
		return declineNotSent
	}
	booked := f.booked(l.Ref)
	for _, o := range others {
		if !o.open() {
			continue
		}
		if onItsWay(f.st, f.clk, o, callAlive) {
			return declineNotSent
		}
		if o.State == legPrepared && !o.Heir {
			continue // that call was stopped before it sent anything
		}
		switch shown := l.Base > o.Base; {
		case shown && booked == l.Base:
			// Everything Dojo shows is booked: the old one is over, this is a real new one.
		case !shown && o.Amount == l.Amount && !l.Heir:
			l.Key, l.Base, l.At, l.Heir = o.Key, o.Base, o.At, true
			if f.save() != nil {
				l.Heir = false
				return declineNotSent
			}
		case f.neverMade(o, l.Base):
		default:
			return declineNotSent
		}
		if closeLeg(f.st, f.clk, o, legTaken) != nil {
			return declineNotSent
		}
	}
	if booked >= 0 && !l.Heir && l.Base-booked >= l.Amount {
		logf("dojo: refund not sent: money went back that this till did not book (%s)", maskRef(l.Ref))
		return declineNotSent
	}
	return ""
}

// neverMade: openWait after its last try, Dojo still shows exactly the total
// from before the open leg o. Only for a total that Dojo does say (RefKnown).
func (f *refunder) neverMade(o otherLeg, shown int64) bool {
	return shown == o.Base && !onItsWay(f.st, f.clk, o, openWait)
}

// settleSale looks at open refunds of the same sale on payments that this one
// does not touch. false: one was made and is not booked, or that cannot be ruled
// out. Dojo is asked only when there is such a refund. A record from before
// v0.2.1 names no sale: it is found when the till names its payment, and else
// taken for one of another sale, which must not be stopped.
func (f *refunder) settleSale() bool {
	var older []otherLeg
	index := []string{}
	if f.rec.Sale != "" {
		index = append(index, saleIndex(f.rec.Sale))
	}
	for _, o := range f.p.OriginalPayments {
		index = append(index, refundIndex(o.TransactionRef))
	}
	for _, prefix := range index {
		found, err := othersIn(f.st, prefix, f.rec.ID)
		if err != nil {
			return false
		}
		older = append(older, found...)
	}
	seen := map[string]bool{}
	for _, o := range older {
		at := o.id + " " + strconv.Itoa(o.leg)
		if seen[at] || !o.open() || slices.ContainsFunc(f.rec.Legs, func(l legRecord) bool { return l.Ref == o.Ref }) {
			continue // settleOthers looks at this refund's own payments
		}
		seen[at] = true
		if onItsWay(f.st, f.clk, o, callAlive) {
			return false
		}
		if o.State == legPrepared && !o.Heir {
			continue // that call was stopped before it sent anything
		}
		in, why := f.look(o.Ref)
		if why != "" || !in.RefKnown {
			logf("dojo: refund not sent: an older one of this sale is open and Dojo does not say how much of its payment went back (%s)", maskRef(o.Ref))
			return false
		}
		booked := in.Refunded > o.Base && f.booked(o.Ref) == in.Refunded
		if !booked && !f.neverMade(o, in.Refunded) {
			logf("dojo: refund not sent: an older one of this sale is open on another payment (%s)", maskRef(o.Ref))
			return false
		}
		if closeLeg(f.st, f.clk, o, legTaken) != nil {
			return false
		}
	}
	return true
}

// send posts leg i and records what is known. "" = refunded.
func (f *refunder) send(i int) string {
	l := &f.rec.Legs[i]
	repeat := l.State == legSent || l.Heir // money may have moved with this key
	if l.State == legTaken {
		return declineUnknown // a later refund settled it: a person decides
	}
	if repeat {
		in, why := f.look(l.Ref)
		if why != "" || in.Refunded < l.Base {
			return declineUnknown
		}
		if in.Refunded > l.Base || !in.RefKnown {
			// Money shows, or Dojo does not say. Dojo does not say how long it keeps a key: a
			// repeat could pay twice, and the money may be another refund's.
			// A manager closes it (closed_refunds).
			return declineUnknown
		}
	}
	if !f.canCall() {
		if repeat {
			return declineUnknown
		}
		return declineNotSent
	}
	now := f.clk.now().Unix()
	if l.State, l.Last = legSent, now; l.At == 0 {
		l.At = now
	}
	if f.save() != nil {
		if repeat {
			return declineUnknown
		}
		l.State = legPrepared // the file may still say so, or say sent: both are safe
		return declineNotSent
	}
	raw, ok := call(f.b, opRefund, map[string]any{"idempotency_key": l.Key, "transaction_ref": l.Ref, "amount_minor": l.Amount})
	var r struct {
		ID string `json:"id"`
	}
	why := ""
	switch code := errCode(raw); {
	case !ok:
		why = declineUnknown // a lost reply: the refund may have happened
	case code != "":
		why = refundDecline(code)
	case json.Unmarshal(raw, &r) != nil || r.ID == "":
		why = declineUnknown // 2xx without a refundId: not proven
	}
	if why == "" {
		l.State, l.ID = legDone, r.ID
		_ = f.save() // not saved: the repeat sends the same key and hears the same refund
		return ""
	}
	if why == declineUnknown || repeat {
		return declineUnknown
	}
	l.State = legVoid // proven: this first try moved nothing
	_ = f.save()
	return why
}

// refundDecline maps the answer to a refund that was sent for the first time.
func refundDecline(code string) string {
	switch code {
	case "refund_denied", "card_required", "not_refundable", "foreign_payment", "no_dispatch":
		return declineRefundDenied
	case "invalid_amount":
		return declineBadRefundAmt // core's or the cloud's ceiling: nothing was sent
	case "unauthorized", "unauthenticated":
		return declineAuthFailed
	case "device_role_forbidden", "not_onboarded", "not_configured", "disabled", "mode_mismatch":
		return code
	case "binding_mismatch", "provider_unavailable", "insecure_endpoint", "request_too_large", "invalid_request":
		return declineNotSent // core or the cloud refused it before Dojo saw it
	}
	return declineUnknown // offline/failed/5xx: never claim "failed" without proof
}

// notSentCode maps a failed look before the refund: nothing was sent.
func notSentCode(code string) string {
	if why := refundDecline(code); why != declineUnknown {
		return why
	}
	return declineNotSent
}
