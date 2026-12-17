package main

// payment.dojo.refund (payment-provider-contract.md, "Finding the original
// payment"). A refund goes by transaction_ref, which for Dojo is the PAYMENT
// INTENT id: POST /payment-intents/{id}/refunds with an idempotencyKey header
// (documented, required, unique per new refund). The reader an original leg was
// paid on is context only. EVERY leg is checked against the intent (it must be
// Captured, same currency, enough left after earlier refunds) before the first
// refund is sent (ADR-0196).

import (
	"encoding/json"
	"strconv"
	"strings"
)

const (
	maxLegs              = 16
	maxRefundRecords     = 16
	refundsKey           = "refunds" // ONE bounded key
	declineUnknownOrig   = "unknown_original_payment"
	declineTooManyLegs   = "too_many_original_payments"
	declineBadRefundAmt  = "invalid_refund_amount"
	declineRefundPart    = "refund_partial"
	declineRefundDenied  = "refund_denied"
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

// ---- sent-refund records: one bounded key ----
//
// A refund whose reply was lost may already have happened at Dojo. The same
// request (same key) replays it there, but the "enough left" check below would
// then fail on money that already went. So a leg is recorded as sent before it
// is posted, and a repeat of a recorded leg skips the check and re-posts the
// same key.

type refundRecord struct {
	Key string `json:"k"`
	ID  string `json:"id,omitempty"`
}

func loadRefunds(kv kvStore) []refundRecord {
	var l []refundRecord
	_ = json.Unmarshal([]byte(kv.get(refundsKey)), &l)
	return l
}

func putRefund(kv kvStore, r refundRecord) {
	list := make([]refundRecord, 0, maxRefundRecords)
	for _, o := range loadRefunds(kv) {
		if o.Key != r.Key {
			list = append(list, o)
		}
	}
	list = append(list, r)
	if len(list) > maxRefundRecords {
		list = list[len(list)-maxRefundRecords:]
	}
	b, _ := json.Marshal(list)
	if err := kv.put(refundsKey, b); err != nil {
		logf("dojo: refund record refused: %v", err)
	}
}

func findRefund(kv kvStore, key string) (refundRecord, bool) {
	for _, r := range loadRefunds(kv) {
		if r.Key == key {
			return r, true
		}
	}
	return refundRecord{}, false
}

// checkLeg reads the intent of a leg and says whether the refund can go. "" =
// yes; else the decline.
func checkLeg(b brokerAPI, l refundLeg, currency string) string {
	raw, ok := call(b, opIntentGet, map[string]string{"id": l.ref})
	if !ok {
		return declineUnknown
	}
	if code := errCode(raw); code != "" {
		switch code {
		case "not_found", "not_refundable":
			return declineRefundDenied // Dojo does not know this payment
		}
		return refundDecline(code)
	}
	var in intentState
	if json.Unmarshal(raw, &in) != nil || in.Status == "" {
		return declineUnknown
	}
	if in.Status != iCaptured {
		return declineRefundDenied // Created, Canceled, Reversed or already fully Refunded
	}
	if currency != "" && !strings.EqualFold(in.Currency, currency) {
		return declineBadRefundAmt
	}
	total := in.Total
	if total < in.Amount+in.Tip {
		total = in.Amount + in.Tip
	}
	if l.amount > total-in.Refunded {
		return declineBadRefundAmt
	}
	return ""
}

// refundMain runs the plan. A refund failing after an earlier leg went through
// is refund_partial; a retry with the same event id replays the done legs
// (idempotencyKey is per event + leg + amount).
func refundMain(b brokerAPI, clk clock, kv kvStore, ev event) (string, string) {
	p := ev.Payload
	legs, reason := planLegs(p)
	if reason != "" {
		return "", reason
	}
	key := func(l refundLeg) string {
		return idemKey("refund", ev.ID, l.ref, strconv.FormatInt(l.amount, 10))
	}
	// 1. validate every leg before any refund is sent.
	for _, l := range legs {
		if _, sent := findRefund(kv, key(l)); sent {
			continue // an earlier try of this very refund: Dojo replays it by key
		}
		if r := checkLeg(b, l, p.Currency); r != "" {
			return "", r
		}
	}
	// 2. send.
	done := 0
	last := ""
	for _, l := range legs {
		k := key(l)
		if rec, ok := findRefund(kv, k); ok && rec.ID != "" {
			last = rec.ID
			done++
			continue
		}
		putRefund(kv, refundRecord{Key: k})
		raw, ok := call(b, opRefund, map[string]any{
			"idempotency_key": k, "transaction_ref": l.ref, "amount_minor": l.amount,
		})
		fail := ""
		var r struct {
			ID string `json:"id"`
		}
		switch code := errCode(raw); {
		case !ok:
			fail = declineUnknown // a lost reply: the refund may have happened
		case code != "":
			fail = refundDecline(code)
		case json.Unmarshal(raw, &r) != nil || r.ID == "":
			fail = declineUnknown // 2xx without a refundId: not proven
		default:
			last = r.ID
			putRefund(kv, refundRecord{Key: k, ID: r.ID})
		}
		if fail != "" {
			if done > 0 {
				return "", declineRefundPart
			}
			return "", fail
		}
		done++
	}
	return truncate(last, maxRefLen), ""
}

func refundDecline(code string) string {
	switch code {
	case "refund_denied", "card_required", "not_refundable", "foreign_payment", "no_dispatch", "not_found":
		return declineRefundDenied
	case "invalid_amount":
		return declineBadRefundAmt // core's or the cloud's ceiling: nothing was sent
	case "unauthorized", "unauthenticated":
		return declineAuthFailed
	case "device_role_forbidden", "not_onboarded", "not_configured", "disabled", "mode_mismatch", "provider_unavailable":
		return code
	}
	return declineUnknown // offline/failed/5xx: never claim "failed" without proof
}
