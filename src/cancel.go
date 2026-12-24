package main

// payment.dojo.cancel: the cashier pressed Cancel, or left the sale. It only
// REQUESTS (contract, A): Dojo takes a cancel only before the card is
// presented. The verdict comes from the authorize that runs, or from
// payment.dojo.status. It may come more than once and for a payment that is
// over; then it does nothing.

import "encoding/json"

func cancelAnswer(b brokerAPI, clk clock, st blobStore, p eventPayload) []byte {
	say := func(what string) []byte {
		j, _ := json.Marshal(map[string]any{"ok": true, "result": what})
		return j
	}
	ev := p.AuthorizeRequestID
	if ev == "" {
		return say("nothing_to_cancel")
	}
	a, found, err := loadAttempt(st, ev)
	if err == nil && found && a.Done {
		return say("already_ended") // never mark: the mark would cancel the next try
	}
	markCancel(st, clk, ev) // first: a running authorize sends the cancel too
	if err != nil || !found {
		return say("noted")
	}
	c := &charger{b: b, clk: clk, st: st, start: clk.now(), a: a, req: request{Event: ev}}
	if a.Session == "" {
		if !a.Sent {
			return say("noted") // nothing is on a machine
		}
		in, _ := c.intent(a.Intent)
		if in == nil {
			return say("noted")
		}
		id, ok := c.pick(in)
		if !ok || id == "" {
			return say("noted")
		}
		c.a.Session = id // not saved: the authorize owns the record
	}
	c.askCancel()
	if c.tooLate {
		return say("too_late")
	}
	return say("requested")
}
