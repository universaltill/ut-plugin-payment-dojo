package main

// payment.dojo.readers (contract: payment-provider-contract.md). Read-only. Ops
// "list" (the shop's Dojo machines, so a manager adds one without typing an id)
// and "state". No per-plugin reader-ID setting exists: the core Card readers
// page owns the readers. Dojo's terminal list carries a real status (Available,
// InUse, Offline); anything unclear is "unknown", which stays selectable: a
// health check never declines a sale.

import (
	"encoding/json"
	"regexp"
)

const (
	maxReaders  = 16  // the contract: rows of one answer
	maxMachines = 250 // machines looked at, so a state beyond the 16th is still known
)

type readerState struct {
	ReaderID string `json:"reader_id"`
	State    string `json:"state"` // ready | busy | offline | needs_setup | unknown
	Reason   string `json:"reason,omitempty"`
}

type listedReader struct {
	ReaderID string `json:"reader_id"`
	Label    string `json:"label"`
	State    string `json:"state"`
}

// terminalInfo is the translated terminal (broker.go): registry id, a label
// and a state. No TID, no update time.
type terminalInfo struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	State string `json:"state"`
}

func stateReason(code string) (state, reason string) {
	switch code {
	case "not_onboarded", "not_configured":
		return "needs_setup", code
	case "":
		return "unknown", ""
	}
	return "unknown", code
}

// listTerminals is Dojo's machine list; with a tid only the machine that has it.
func listTerminals(b brokerAPI, tid string) ([]terminalInfo, string) {
	raw, ok := call(b, opTerminalsList, map[string]string{"tid": tid})
	if !ok {
		return nil, "network_error"
	}
	if c := errCode(raw); c != "" {
		return nil, c
	}
	var r struct {
		Terminals []terminalInfo `json:"terminals"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return nil, "dojo_error"
	}
	return r.Terminals, ""
}

// readerStates answers with ONE terminals_list call for all refs (core gives
// the hook about 3 s in total).
func readerStates(b brokerAPI, refs []string, manualTID bool) []readerState {
	if len(refs) > maxReaders {
		refs = refs[:maxReaders]
	}
	terms, listErr := listTerminals(b, "")
	have := map[string]string{}
	for _, t := range terms {
		have[t.ID] = t.State
	}
	out := make([]readerState, 0, len(refs))
	for _, ref := range refs {
		rs := readerState{ReaderID: ref, State: "unknown"}
		_, listed := dojoTerminal(ref)
		switch {
		case !listed && manualTID && tidRe.MatchString(ref) && listErr == "":
			// A typed TID: a second call, only for shops that typed one.
			if t, why := listTerminals(b, ref); why == "" && len(t) == 1 {
				rs.State = t[0].State
			} else if why == "" {
				rs.State, rs.Reason = "needs_setup", declineInvalidReader
			}
		case !listed:
			rs.Reason = declineInvalidReader
		case listErr != "":
			rs.State, rs.Reason = stateReason(listErr)
		case have[ref] != "":
			rs.State = have[ref]
		}
		out = append(out, rs)
	}
	return out
}

func listReaders(b brokerAPI) ([]listedReader, string) {
	terms, reason := listTerminals(b, "")
	if reason != "" {
		return nil, reason
	}
	rows := []listedReader{}
	for _, t := range terms {
		if len(rows) >= maxReaders || !validRegistryID(t.ID) {
			continue
		}
		rows = append(rows, listedReader{ReaderID: t.ID, Label: t.Label, State: t.State})
	}
	return rows, ""
}

// readersAnswer is the stdout JSON of the hook. Any other op answers an empty
// list.
func readersAnswer(b brokerAPI, manualTID bool, p eventPayload) []byte {
	switch p.Op {
	case "list":
		rows, reason := listReaders(b)
		resp := map[string]any{"readers": rows}
		if reason != "" {
			resp = map[string]any{"readers": []listedReader{}, "error": reason}
		}
		out, _ := json.Marshal(resp)
		return out
	case "state":
		out, _ := json.Marshal(map[string]any{"readers": readerStates(b, p.Readers, manualTID)})
		return out
	}
	return []byte(`{"readers":[]}`)
}

// tidRe is a TID, the "8-digit identifier printed on receipts" (API schema
// TerminalProperties); Dojo's virtual test machines end in letters (SIP0).
var tidRe = regexp.MustCompile(`^[0-9A-Za-z]{8}$`)

// resolveReader is the machine to charge. A manager may type the TID printed on
// the receipt instead of picking from the list (Dojo's go-live checklist asks
// for one of the two): it is looked up in Dojo's list on each payment. Dojo
// documents no lookup by TID. The TID is never logged, listed or stored here.
func (c *charger) resolveReader(id string) (reader, reason string) {
	if _, ok := dojoTerminal(id); ok {
		return id, ""
	}
	if !c.opts.manualTID || !tidRe.MatchString(id) {
		return "", declineInvalidReader // not a machine id this plugin listed
	}
	if !c.canCall() {
		return "", declineNetwork
	}
	terms, why := listTerminals(c.b, id)
	switch {
	case why != "":
		if reason = brokerDecline(why); reason == declineUnknown {
			reason = declineNetwork // only the list was asked for: nothing is on a machine
		}
		return "", reason
	case len(terms) != 1:
		return "", declineInvalidReader
	}
	return terms[0].ID, ""
}
