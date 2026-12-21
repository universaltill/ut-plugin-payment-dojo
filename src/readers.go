package main

// payment.dojo.readers (contract: payment-provider-contract.md). Read-only. Ops
// "list" (the shop's Dojo machines, so a manager adds one without typing an id)
// and "state". No per-plugin reader-ID setting exists: the core Card readers
// page owns the readers. Dojo's terminal list carries a real status (Available,
// InUse, Offline); anything unclear is "unknown", which stays selectable: a
// health check never declines a sale.

import "encoding/json"

const maxReaders = 16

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

func listTerminals(b brokerAPI) ([]terminalInfo, string) {
	raw, ok := call(b, opTerminalsList, struct{}{})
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
func readerStates(b brokerAPI, refs []string) []readerState {
	if len(refs) > maxReaders {
		refs = refs[:maxReaders]
	}
	terms, listErr := listTerminals(b)
	have := map[string]string{}
	for _, t := range terms {
		have[t.ID] = t.State
	}
	out := make([]readerState, 0, len(refs))
	for _, ref := range refs {
		rs := readerState{ReaderID: ref, State: "unknown"}
		switch {
		case func() bool { _, ok := dojoTerminal(ref); return !ok }():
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
	terms, reason := listTerminals(b)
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
func readersAnswer(b brokerAPI, p eventPayload) []byte {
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
		out, _ := json.Marshal(map[string]any{"readers": readerStates(b, p.Readers)})
		return out
	}
	return []byte(`{"readers":[]}`)
}
