package main

// Held payments (ut-docs#8577, contract section C): payment.dojo.capture and
// payment.dojo.release. A hold is a payment intent with captureMode Manual
// (authorize.go places it). Dojo has no idempotency key for a capture or a
// reversal, and says that several partial captures are possible, so a capture
// is written down, the intent is read, it is sent ONCE, and afterwards only the
// intent says what happened. A capture whose answer was lost is never sent
// again. The preview switch stops new holds only: an open one can always be
// captured or released.

import (
	"encoding/json"
	"time"
)

// holdLife is autoExpireIn (dd.hh:MM:ss, "less than 7 days"); with
// autoExpireAction Release an unused hold gives the money back by itself.
const holdLife = "06.23:00:00"

type holdRecord struct {
	ID     string `json:"id"` // the event id
	Ref    string `json:"r"`
	Kind   string `json:"k"`
	Amount int64  `json:"a,omitempty"`
	Sent   bool   `json:"n"`
	Before int64  `json:"b"` // captured on the intent before this one
	At     int64  `json:"at"`
	Done   bool   `json:"d"`
}

func holdName(ref string) string { return "hc-" + nameHash(ref) }

func holdFail(code string) []byte {
	j, _ := json.Marshal(map[string]any{"ok": false, "error": code})
	return j
}

func (in intentState) captured() (sum int64, waiting bool) {
	for _, c := range in.Captures {
		switch c.Status {
		case "Successful":
			sum += c.Amount
		case "Declined", "Failed":
		default:
			waiting = true // Created, or a word we do not know
		}
	}
	return sum, waiting
}

// stillHeld: Dojo shows the hold and no capture, also none on its way.
func (in intentState) stillHeld() bool {
	sum, waiting := in.captured()
	return in.Status == iAuthorized && sum == 0 && !waiting
}

type holder struct {
	b     brokerAPI
	clk   clock
	st    blobStore
	start time.Time
	p     eventPayload
}

// look retries for a moment: Dojo does not say when a capture shows [U].
func (h *holder) look(until func(intentState) bool) (in intentState, ok bool) {
	for range 3 {
		in = intentState{}
		if h.clk.now().Sub(h.start)+relayCallMax > refundGate {
			return in, false
		}
		if _, ok = readOp(h.b, opIntentGet, h.p.TransactionRef, &in); ok && in.Status != "" && until(in) {
			return in, true
		}
		h.clk.sleep(pollInterval)
	}
	return in, ok && in.Status != ""
}

func anyState(intentState) bool { return true }

func newHolder(b brokerAPI, clk clock, st blobStore, p eventPayload) *holder {
	return &holder{b: b, clk: clk, st: st, start: clk.now(), p: p}
}

func captureAnswer(b brokerAPI, clk clock, st blobStore, ev event) []byte {
	p := ev.Payload
	h := newHolder(b, clk, st, p)
	if ev.ID == "" || !idRe.MatchString(p.TransactionRef) || p.Amount <= 0 || p.HeldAmount > 0 && p.Amount > p.HeldAmount {
		return holdFail("invalid_request")
	}
	var rec holdRecord
	found, err := loadFile(st, holdName(p.TransactionRef), &rec)
	if err != nil {
		return holdFail(declineUnknown)
	}
	if found && rec.Sent && rec.Kind == "capture" {
		// A capture of this hold was sent before: only read, whatever this call asks.
		in, ok := h.look(func(in intentState) bool { return captureShows(in, rec) })
		switch {
		case !ok:
			return holdFail(declineUnknown)
		case captureShows(in, rec) && rec.ID == ev.ID && rec.Amount == p.Amount:
			return h.captured(rec)
		}
		return holdFail(declineUnknown)
	}
	if !found {
		prune(st, "hc-", clk.now(), refundKeep)
	}
	in, ok := h.look(anyState)
	switch {
	case !ok:
		return holdFail(declineUnknown)
	case in.Status == iReversed:
		return holdFail("hold_gone")
	case !in.stillHeld():
		return holdFail(declineUnknown) // captured by somebody else, or a word that does not fit
	case in.Amount < p.Amount:
		return holdFail("still_held") // Dojo holds less than the till thinks
	}
	rec = holdRecord{ID: ev.ID, Ref: p.TransactionRef, Kind: "capture", Amount: p.Amount, Sent: true, At: clk.now().Unix()}
	if saveFile(st, holdName(p.TransactionRef), rec) != nil {
		return holdFail("still_held") // not sent: a repeat could not know
	}
	raw, got := call(b, opCapture, map[string]any{"id": p.TransactionRef, "amount_minor": p.Amount})
	code := errCode(raw)
	if got && code == "" {
		if in, ok := h.look(func(in intentState) bool { return captureShows(in, rec) }); ok && captureShows(in, rec) {
			return h.captured(rec)
		}
		return holdFail(declineUnknown) // Dojo took it, the end does not show yet
	}
	if got && code != "offline" && !isLostReply(raw) {
		// Refused: is the hold untouched?
		if in, ok := h.look(anyState); ok && in.stillHeld() {
			rec.Sent, rec.Done = false, true
			if saveFile(st, holdName(p.TransactionRef), rec) == nil {
				return holdFail("still_held")
			}
		}
	}
	return holdFail(declineUnknown)
}

// captureShows: exactly this capture, and no other, is on the intent.
func captureShows(in intentState, rec holdRecord) bool {
	sum, waiting := in.captured()
	return in.Status == iCaptured && !waiting && sum == rec.Amount
}

func (h *holder) captured(rec holdRecord) []byte {
	rec.Done, rec.At = true, h.clk.now().Unix()
	_ = saveFile(h.st, holdName(rec.Ref), rec)
	j, _ := json.Marshal(map[string]any{"ok": true, "captured_amount": rec.Amount, "transaction_ref": rec.Ref})
	return j
}

// releaseAnswer gives a hold back: POST /payment-intents/{id}/reversal, always
// the full amount, so a repeat can do no harm.
func releaseAnswer(b brokerAPI, clk clock, st blobStore, ev event) []byte {
	p := ev.Payload
	h := newHolder(b, clk, st, p)
	if ev.ID == "" || !idRe.MatchString(p.TransactionRef) {
		return holdFail("invalid_request")
	}
	var rec holdRecord
	found, err := loadFile(st, holdName(p.TransactionRef), &rec)
	if err != nil || found && rec.Sent && rec.Kind == "capture" {
		return holdFail(declineUnknown) // a capture may have gone through
	}
	gone := func(in intentState) bool { return in.Status == iReversed }
	in, ok := h.look(anyState)
	switch {
	case !ok:
		return holdFail(declineUnknown)
	case gone(in):
		return []byte(`{"ok":true}`) // by an earlier call, by Dojo's own expiry, or in Dojo's portal
	case !in.stillHeld():
		return holdFail(declineUnknown)
	}
	raw, got := call(b, opReversal, map[string]any{"id": p.TransactionRef})
	in, ok = h.look(gone)
	switch code := errCode(raw); {
	case ok && gone(in):
		return []byte(`{"ok":true}`)
	case ok && in.stillHeld() && got && code != "" && code != "offline" && !isLostReply(raw):
		return holdFail("still_held") // Dojo refused, and the hold stands
	}
	return holdFail(declineUnknown)
}

// holdStatus is payment.dojo.status with kind capture or release.
func holdStatus(b brokerAPI, st blobStore, p eventPayload) []byte {
	pending := []byte(`{"outcome":"pending"}`)
	if !idRe.MatchString(p.TransactionRef) {
		return pending
	}
	var rec holdRecord
	found, err := loadFile(st, holdName(p.TransactionRef), &rec)
	var in intentState
	if _, ok := readOp(b, opIntentGet, p.TransactionRef, &in); !ok || err != nil {
		return pending
	}
	approved, _ := json.Marshal(map[string]any{"outcome": "approved", "amount": p.Amount, "transaction_ref": p.TransactionRef})
	switch {
	case p.Kind == "capture" && found && rec.Sent && rec.ID == p.AuthorizeRequestID && rec.Amount == p.Amount && captureShows(in, rec):
		return approved
	case p.Kind == "capture" && !(found && rec.Sent) && in.stillHeld():
		return []byte(`{"outcome":"declined"}`) // this till never sent one, and Dojo shows none
	case p.Kind == "release" && in.Status == iReversed:
		return approved
	}
	return pending
}

// raiseHold raises a hold to a new TOTAL: POST /payment-intents/{id}/amount.
// The till has no seam for it (contract: ".increment" is later work) and the
// relay op is not in the manifest, so no event reaches it; it is proven
// against the fake only. [U] Dojo's page for changing an amount allows it only
// for online intents, the Pay at Counter page shows it for card machines.
func raiseHold(b brokerAPI, clk clock, st blobStore, on bool, p eventPayload) []byte {
	if !on {
		return notEnabled()
	}
	h := newHolder(b, clk, st, p)
	if !idRe.MatchString(p.TransactionRef) || p.Amount <= 0 {
		return holdFail("invalid_request")
	}
	in, ok := h.look(anyState)
	switch {
	case !ok || !in.stillHeld() || !currencyOK(p.Currency):
		return holdFail(declineUnknown)
	case p.Amount < in.Amount:
		return holdFail("still_held") // Dojo refuses a lower total
	}
	if p.Amount > in.Amount {
		// A new total: a repeat after a lost answer cannot raise it twice.
		_, _ = call(b, opRaiseHold, map[string]any{"id": p.TransactionRef, "amount_minor": p.Amount, "currency": p.Currency})
		if in, ok = h.look(func(in intentState) bool { return in.Amount == p.Amount }); !ok || !in.stillHeld() || in.Amount != p.Amount {
			return holdFail(declineUnknown)
		}
	}
	j, _ := json.Marshal(map[string]any{"ok": true, "held_amount": in.Amount})
	return j
}
