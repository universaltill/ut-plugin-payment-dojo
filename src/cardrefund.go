package main

// A refund on the card machine (ut-docs#8576): Dojo's session types
// MatchedRefund (to the card, against the original payment) and UnlinkedRefund
// (any amount to any card). Dojo advises the ordinary refund (refund.go) where
// the original payment is known, and this plugin always uses it.
//
// NOT REACHABLE on a till: the payment contract lists ".refund_card" as later
// work, the manifest declares neither the hook nor the two relay ops, and the
// cloud refuses an op that is not declared. An unlinked refund needs an owner
// decision and a manager's approval in core first: it can send any amount to
// anybody. Proven against the fake only.
//
// There is no idempotency key for a session and no list of sessions, so the
// answer of a create that was lost can never be looked up for an unlinked
// refund: it stays unknown. A matched one shows on the original payment.

import (
	"slices"
	"time"
)

type cardRefundRecord struct {
	ID      string `json:"id"`
	Session string `json:"t,omitempty"`
	Amount  int64  `json:"a"`
	Ref     string `json:"r,omitempty"` // matched: the original payment intent
	Sent    bool   `json:"n"`
	Told    string `json:"o,omitempty"` // the end the till heard: "" | approved | a decline code
	At      int64  `json:"at"`
	Done    bool   `json:"d"`
}

// cardRefund answers like refundMain: the reference (session id), or why not.
func cardRefund(b brokerAPI, clk clock, st blobStore, opts options, unlinked, managerApproved bool, ev event) (ref, reason string) {
	p := ev.Payload
	name := "cr-" + nameHash(ev.ID)
	var rec cardRefundRecord
	found, err := loadFile(st, name, &rec)
	if err != nil {
		return "", declineUnknown
	}
	c := &charger{b: b, clk: clk, st: st, start: clk.now(), req: request{Event: ev.ID, Wait: p.Wait}}
	save := func() error {
		rec.At = clk.now().Unix()
		return saveFile(st, name, rec)
	}
	end := func(why string) (string, string) {
		if why == declineUnknown {
			return "", why
		}
		rec.Done, rec.Told = true, "approved"
		if why != "" {
			rec.Told = why
		}
		_ = save()
		if why != "" {
			return "", why
		}
		return rec.Session, ""
	}
	if found && rec.Sent {
		switch {
		case rec.Told == "approved":
			return rec.Session, ""
		case rec.Told != "":
			return "", rec.Told // over: a new refund has a new id
		case rec.Session == "" || rec.Amount != p.Amount:
			return "", declineUnknown // the create's answer was lost: no way to look it up
		}
		return end(c.followRefund(rec.Session))
	}
	switch {
	case !opts.cardRefunds:
		return "", "disabled"
	case unlinked && !managerApproved:
		return "", "not_permitted"
	case ev.ID == "":
		return "", declineNotSent
	case p.Amount <= 0:
		return "", declineBadRefundAmt
	case !currencyOK(p.Currency):
		return "", declineCurrency
	}
	reader, why := c.resolveReader(p.ReaderID)
	if why != "" {
		if why == declineNetwork {
			why = declineNotSent
		}
		return "", why
	}
	op := opUnlinkedCard
	body := map[string]any{"terminal_id": reader, "amount_minor": p.Amount, "currency": p.Currency}
	rec = cardRefundRecord{ID: ev.ID, Amount: p.Amount, Sent: true}
	if !unlinked {
		if !idRe.MatchString(p.TransactionRef) {
			return "", declineUnknownOrig
		}
		// The same checks and the same open refunds as an ordinary refund.
		f := &refunder{b: b, clk: clk, st: st, start: c.start, rec: refundRecord{ID: ev.ID}, p: p}
		if why := f.check(&legRecord{Ref: p.TransactionRef, Amount: p.Amount}); why != "" {
			return "", why
		}
		others, err := othersOn(st, p.TransactionRef, ev.ID)
		if err != nil || slices.ContainsFunc(others, otherLeg.open) {
			return "", declineNotSent
		}
		op, rec.Ref = opMatchedCard, p.TransactionRef
		body["intent_id"] = p.TransactionRef
	}
	if !c.canCall() || save() != nil {
		return "", declineNotSent
	}
	raw, ok := call(b, op, body)
	code := errCode(raw)
	var s sessionState
	switch {
	case !ok || isLostReply(raw):
		return "", declineUnknown
	case code != "":
		if why := brokerDecline(code); why != declineUnknown {
			if why == "provider_unavailable" {
				why = declineNotSent
			}
			return end(why)
		}
		return "", declineUnknown
	case decode(raw, &s) != nil || !idRe.MatchString(s.ID):
		return "", declineUnknown
	}
	rec.Session = s.ID
	_ = save()
	return end(c.followRefund(s.ID))
}

// followRefund follows a refund session to its end: "" = the money went back.
func (c *charger) followRefund(session string) string {
	pl, asked := c.plan(), time.Time{}
	for c.canCall() && c.elapsed() < pl.hard {
		if s, _ := c.session(session); s != nil {
			switch s.Status {
			case sCaptured: // Dojo's checklist: "Captured" = the refund was successful
				return ""
			case sDeclined, sSigReject:
				return declineRefundDenied
			case sCanceled:
				return declineCancelled
			case sExpired:
				return declineUnknown
			}
		}
		if c.elapsed() >= pl.poll && c.clk.now().Sub(asked) >= cancelEvery {
			asked = c.clk.now()
			_, _ = call(c.b, opSessionCancel, map[string]string{"id": session})
		}
		c.clk.sleep(pollInterval)
	}
	return declineUnknown
}
