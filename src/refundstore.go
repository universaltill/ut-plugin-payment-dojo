package main

// The records of refunds: one file per refund, and one small index file per
// payment and refund ("ri-<payment>-<refund>") that finds the others of the
// same payment.

import (
	"errors"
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
	legTaken = "taken" // the later one took over its key and its money
	legShown = "shown" // Dojo shows its money beside the later one's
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
	At   int64       `json:"at"`
	Done bool        `json:"d"` // nothing of it is open
}

func refundName(id string) string   { return "rf-" + nameHash(id) }
func refundIndex(ref string) string { return "ri-" + nameHash(ref)[:20] + "-" }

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
		if l.State == legPrepared || l.State == legSent {
			r.Done = false
		}
		r.Refs = append(r.Refs, l.Ref)
	}
	name := refundName(r.ID)
	for _, ref := range r.Refs {
		if err := putChecked(st, refundIndex(ref)+strings.TrimPrefix(name, "rf-"), []byte("1")); err != nil {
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

func (o otherLeg) open() bool { return o.State == legPrepared || o.State == legSent }

func othersOn(st blobStore, ref, notID string) ([]otherLeg, error) {
	names, err := st.list()
	if err != nil {
		return nil, err
	}
	var out []otherLeg
	for _, n := range names {
		h, ok := strings.CutPrefix(n, refundIndex(ref))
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
			if l.Ref == ref {
				out = append(out, otherLeg{r.ID, i, l})
			}
		}
	}
	return out, nil
}

// closeLeg ends another refund's open leg, on the newest version of its record.
func closeLeg(st blobStore, clk clock, o otherLeg, state string) error {
	r, found, err := loadRefund(st, o.id)
	if err != nil || !found || o.leg >= len(r.Legs) {
		return errors.Join(err, errors.New("the refund record is gone"))
	}
	r.Legs[o.leg].State = state
	return saveRefund(st, clk, r)
}

// applyClosed takes the decisions of a manager about unknown refunds of this
// sale (contract: closed_refunds): "refunded" counts the open legs as done,
// "not_refunded" forgets them. Only open legs change, never this refund's
// own record. Best effort: a record that cannot be changed stays open, so it
// keeps blocking, which is safe.
func applyClosed(st blobStore, clk clock, self string, closed []closedRefund) {
	for _, c := range closed {
		state := map[string]string{"refunded": legDone, "not_refunded": legVoid}[c.Decision]
		if state == "" || c.RefundID == "" || c.RefundID == self {
			continue
		}
		r, found, err := loadRefund(st, c.RefundID)
		if err != nil || !found {
			continue
		}
		changed := false
		for i := range r.Legs {
			if l := &r.Legs[i]; l.State == legPrepared || l.State == legSent {
				l.State, changed = state, true
			}
		}
		if changed && saveRefund(st, clk, r) == nil {
			logf("dojo: a refund closed by a manager no longer blocks (%s)", c.Decision)
		}
	}
}
