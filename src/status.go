package main

// payment.dojo.status: what happened to one payment (ut-docs#6577, contract
// section A). Read-only at Dojo. While the authorize runs the till asks every
// 3 s, only for the words on the waiting panel: that is answered from the note
// the authorize leaves, with no call. Otherwise Dojo is asked. The only thing
// written is that the till now knows the end of a try.

import (
	"encoding/json"
	"time"
)

func statusAnswer(b brokerAPI, clk clock, st blobStore, p eventPayload) []byte {
	say := func(m map[string]any) []byte {
		j, _ := json.Marshal(m)
		return j
	}
	pending := func(word string) []byte {
		m := map[string]any{"outcome": "pending"}
		if word != "" {
			m["progress"] = word
		}
		return say(m)
	}
	ev := p.AuthorizeRequestID
	if ev == "" || p.Amount <= 0 {
		return pending("")
	}
	switch p.Kind {
	case "", "authorize":
	case "capture", "release":
		return holdStatus(b, st, p)
	default:
		return pending("")
	}
	if n, ok := runningNote(st, clk, ev); ok {
		if cancelAsked(st, ev) {
			return pending(cancelling)
		}
		return pending(n.Word)
	}
	a, found, err := loadAttempt(st, ev)
	if err != nil || !found {
		return pending("") // no record is no proof: Dojo cannot be searched by our reference
	}
	c := &charger{b: b, clk: clk, st: st, start: clk.now(), a: a,
		req: request{Event: ev, Amount: p.Amount, Currency: p.Currency, Hold: a.Hold}}
	if a.Session == "" {
		if a.Sent {
			in, _ := c.intent(a.Intent)
			if in == nil {
				return pending("")
			}
			id, ok := c.pick(in)
			switch {
			case in.Status != iCreated:
				return c.tell(c.settle(), a, "", say, pending)
			case !ok:
				return pending("")
			case id != "":
				c.a.Session = id
			}
		}
		if c.a.Session == "" {
			if a.Sent {
				// A session request may have been sent, and Dojo's history
				// lists "past events": it may not show a live one.
				return pending("")
			}
			if !a.Done && clk.now().Sub(time.Unix(a.At, 0)) <= planFor(maxWait).gate {
				return pending("") // the authorize may still be on its way to the machine
			}
			// The record is written before a session is asked for: none was.
			return say(map[string]any{"outcome": "not_found"})
		}
	}
	s, _ := c.session(c.a.Session)
	if s == nil {
		return pending("")
	}
	o, done := c.final(s.Status)
	if !done {
		return pending(progressWord(s.Status))
	}
	return c.tell(o, a, s.Status, say, pending)
}

// tell answers with an end and closes the record, unless a newer try was
// written meanwhile.
func (c *charger) tell(o outcome, seen attempt, status string, say func(map[string]any) []byte, pending func(string) []byte) []byte {
	if !o.approved && !o.proved {
		return pending("")
	}
	if now, found, err := loadAttempt(c.st, seen.Event); err == nil && found && now.At == seen.At && now.Seq == seen.Seq && now.Session == seen.Session && now.Done == seen.Done {
		c.a.Done, c.a.Paid = true, o.approved
		_ = c.save() // not saved: the next Pay reports the same end once more
		_ = c.st.del(cancelName(seen.Event))
	}
	if !o.approved {
		word := "declined"
		if status == sCanceled {
			word = "cancelled"
		}
		return say(map[string]any{"outcome": word, "decline_code": o.reason})
	}
	m := map[string]any{"outcome": "approved", "amount": c.req.Amount, "transaction_ref": o.ref}
	if o.auth != "" {
		m["auth_code"] = o.auth
	}
	if o.tip > 0 {
		m["tip_amount"] = o.tip
	}
	if o.held {
		m["held"] = true
	}
	return say(m)
}
