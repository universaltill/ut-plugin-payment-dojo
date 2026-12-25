package main

// The records of refunds: one file per refund, and one small index file per
// payment and refund ("ri-<payment>-<refund>") that finds the others of the
// same payment ("rs-<sale>-<refund>": of the same sale).

import (
	"errors"
	"slices"
	"strings"
	"time"
)

// States of one leg. They only go forward, except to void.
const (
	legPrepared = "prepared" // written, Dojo not asked
	legSent     = "sent"     // written before Dojo is asked: open until it is known
	legDone     = "done"
	legVoid     = "void" // proven: this try moved no money, and the till was told
	// Closed by a later refund of the same payment (settleOthers); the till
	// was never told how this one ended:
	legTaken = "taken" // the later one took over its key, or its money is in the till's books
)

type legRecord struct {
	Ref    string `json:"r"`
	Amount int64  `json:"a"`
	Key    string `json:"k"` // the idempotency key it was sent with
	Base   int64  `json:"b"` // what Dojo showed as refunded before it was sent
	State  string `json:"s,omitempty"`
	ID     string `json:"i,omitempty"` // Dojo's refund id
	At     int64  `json:"t"`           // when Key was first sent
	Last   int64  `json:"l"`           // the last try: a call may still be running
	Heir   bool   `json:"h,omitempty"` // Key comes from another refund of unknown outcome, now closed
}

type refundRecord struct {
	ID   string      `json:"id"` // the refund's event id
	Legs []legRecord `json:"legs"`
	Refs []string    `json:"refs"`
	Sale string      `json:"sale,omitempty"` // "" before v0.2.1, or not known
	At   int64       `json:"at"`
	Done bool        `json:"d"` // nothing of it is open
}

func refundName(id string) string   { return "rf-" + nameHash(id) }
func refundIndex(ref string) string { return "ri-" + nameHash(ref)[:20] + "-" }
func saleIndex(sale string) string  { return "rs-" + nameHash(sale)[:20] + "-" }

const refundKeep = 120 * 24 * time.Hour

func loadRefund(st blobStore, id string) (r refundRecord, found bool, err error) {
	found, err = loadFile(st, refundName(id), &r)
	if found && r.ID != id {
		return refundRecord{}, false, errors.New("the record belongs to another refund")
	}
	return r, found, err
}

func saveRefund(st blobStore, clk clock, r refundRecord) error {
	r.At, r.Done, r.Refs = clk.now().Unix(), true, nil
	for _, l := range r.Legs {
		if l.open() {
			r.Done = false
		}
		r.Refs = append(r.Refs, l.Ref)
	}
	name := refundName(r.ID)
	var index []string
	for _, ref := range r.Refs {
		index = append(index, refundIndex(ref))
	}
	if r.Sale != "" {
		index = append(index, saleIndex(r.Sale))
	}
	for _, prefix := range index {
		if err := putChecked(st, prefix+strings.TrimPrefix(name, "rf-"), []byte("1")); err != nil {
			logf("dojo: refund record refused: %v", err)
			return err
		}
	}
	err := saveFile(st, name, r)
	if err != nil {
		logf("dojo: refund record refused: %v", err)
	}
	return err
}

// otherLeg is a leg of ANOTHER refund on the same payment.
type otherLeg struct {
	id  string // that refund's event id
	leg int
	legRecord
}

func (l legRecord) open() bool { return l.State == legPrepared || l.State == legSent }

// othersOn lists the legs of other refunds on one payment.
func othersOn(st blobStore, ref, notID string) ([]otherLeg, error) {
	all, err := othersIn(st, refundIndex(ref), notID)
	return slices.DeleteFunc(all, func(o otherLeg) bool { return o.Ref != ref }), err
}

// othersIn lists every leg of the other refunds under one index.
func othersIn(st blobStore, index, notID string) ([]otherLeg, error) {
	names, err := st.list()
	if err != nil {
		return nil, err
	}
	var out []otherLeg
	for _, n := range names {
		h, ok := strings.CutPrefix(n, index)
		if !ok {
			continue
		}
		var r refundRecord
		found, err := loadFile(st, "rf-"+h, &r)
		if err != nil {
			return nil, err
		}
		if !found || r.ID == notID {
			continue // an index file whose record was never written: nothing was sent
		}
		for i, l := range r.Legs {
			out = append(out, otherLeg{r.ID, i, l})
		}
	}
	return out, nil
}

// closeLeg ends another refund's open leg.
func closeLeg(st blobStore, clk clock, o otherLeg, state string) error {
	return changeLeg(st, clk, o, func(l *legRecord) { l.State = state })
}

// onItsWay: the leg was tried less than wait ago, so its request may still
// arrive or its call may still run. A time in the future (the clock was ahead
// then) becomes now: the leg blocks for one wait, not until the clock gets there.
func onItsWay(st blobStore, clk clock, o otherLeg, wait time.Duration) bool {
	now := clk.now().Unix()
	if o.Last > now {
		logf("dojo: an open refund has a time in the future; it counts from now")
		_ = changeLeg(st, clk, o, func(l *legRecord) { l.Last, l.At = now, min(l.At, now) })
		return true
	}
	return now-o.Last < int64(wait/time.Second)
}

// changeLeg changes a leg on the newest version of its record.
func changeLeg(st blobStore, clk clock, o otherLeg, change func(*legRecord)) error {
	r, found, err := loadRefund(st, o.id)
	if err != nil || !found || o.leg >= len(r.Legs) {
		return errors.Join(err, errors.New("the refund record is gone"))
	}
	change(&r.Legs[o.leg])
	return saveRefund(st, clk, r)
}

// applyRefunded counts the open legs of refunds that a manager closed as
// "refunded" as done (contract: closed_refunds). Never this refund's own record.
// Best effort: a record that cannot be changed stays open and keeps blocking.
// "not_refunded" is not believed: see closedNotMade.
func applyRefunded(st blobStore, clk clock, self string, closed []closedRefund) {
	for _, c := range closed {
		if c.Decision == decidedRefunded && c.RefundID != "" && c.RefundID != self && !saidNotRefunded(closed, c.RefundID) {
			endLegs(st, clk, c.RefundID, legDone)
		}
	}
}

const (
	decidedRefunded    = "refunded"
	decidedNotRefunded = "not_refunded"
)

// saidNotRefunded: of two decisions about one refund the careful one counts.
func saidNotRefunded(closed []closedRefund, id string) bool {
	return slices.Contains(closed, closedRefund{RefundID: id, Decision: decidedNotRefunded})
}

// endLegs gives the open legs of a closed refund their end.
func endLegs(st blobStore, clk clock, id, state string) {
	r, found, err := loadRefund(st, id)
	if err != nil || !found {
		return
	}
	changed := false
	for i := range r.Legs {
		if l := &r.Legs[i]; l.open() {
			l.State, changed = state, true
		}
	}
	if changed && saveRefund(st, clk, r) == nil {
		logf("dojo: a refund closed by a manager no longer blocks (%s)", state)
	}
}
