package main

// Small notes between plugin calls of the same payment: the running authorize
// tells payment.dojo.status and payment.dojo.prompt what the machine shows, and
// payment.dojo.cancel tells the authorize that the cashier pressed Cancel. One
// file per payment: two payments on two machines do not disturb each other.

import (
	"encoding/json"
	"time"
)

const (
	noteEvery = 10 * time.Second
	// noteLife: an older note is not from a running authorize. The longest gap
	// between two notes is noteEvery, one relay call and one pause.
	noteLife = 30 * time.Second
)

// Contract words of a pending payment (payment-provider-contract.md, A).
const (
	onMachine    = "on_machine"
	notOnMachine = "not_on_machine"
	cancelling   = "cancelling"
)

type progressNote struct {
	Word string `json:"w,omitempty"`
	// Ask is the terminal session that waits for a signature check ("" = none).
	Ask string `json:"q,omitempty"`
	At  int64  `json:"at"`
	// Done lets the clean-up delete a note that a stopped call left behind.
	Done bool `json:"d"`
}

func noteName(event string) string   { return "pn-" + nameHash(event) }
func cancelName(event string) string { return "cx-" + nameHash(event) }

func writeNote(st blobStore, clk clock, event string, n progressNote) {
	n.At, n.Done = clk.now().Unix(), true
	b, _ := json.Marshal(n)
	if err := st.put(noteName(event), b); err != nil {
		logf("dojo: progress note refused: %v", err) // the panel says less, the payment goes on
	}
}

// runningNote is the note of an authorize of this event that still runs.
func runningNote(st blobStore, clk clock, event string) (progressNote, bool) {
	var n progressNote
	if event == "" {
		return n, false
	}
	if ok, err := loadFile(st, noteName(event), &n); err != nil || !ok {
		return n, false
	}
	age := clk.now().Sub(time.Unix(n.At, 0))
	return n, age >= -time.Second && age <= noteLife
}

func markCancel(st blobStore, clk clock, event string) {
	b, _ := json.Marshal(progressNote{At: clk.now().Unix(), Done: true})
	if err := putChecked(st, cancelName(event), b); err != nil {
		logf("dojo: cancel marker refused: %v", err)
	}
}

// cancelAsked: the cashier asked to cancel exactly this payment.
func cancelAsked(st blobStore, event string) bool {
	_, ok, err := st.get(cancelName(event))
	return err == nil && ok
}

// progressWord is the contract's word for a session status ("" = none fits).
// InitiateRequested: Dojo has it, the machine has not taken it yet.
func progressWord(status string) string {
	switch status {
	case sInitReq:
		return notOnMachine
	case sCancelReq:
		return cancelling
	case sInitiated, sSigRequired, sSigAccepted, sAuthorized:
		return onMachine
	}
	return ""
}
