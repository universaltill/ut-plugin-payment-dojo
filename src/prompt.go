package main

// payment.dojo.prompt: the machine waits for a signature check (ut-docs#8578,
// contract section B). "get" reads the note of the running authorize, no call.
// "answer" passes the cashier's word on. The plugin never answers by itself;
// Dojo takes an unanswered signature as accepted after 80 s (docs: Signature
// verification), and the authorize then reports what Dojo did.

import "encoding/json"

func promptAnswer(b brokerAPI, clk clock, st blobStore, on bool, p eventPayload) []byte {
	fail := func(code string) []byte {
		j, _ := json.Marshal(map[string]any{"ok": false, "error": code})
		return j
	}
	switch p.Op {
	case "get":
		n, running := runningNote(st, clk, p.AuthorizeRequestID)
		if !on || !running || n.Ask == "" {
			return []byte(`{"prompt":null}`)
		}
		j, _ := json.Marshal(map[string]any{"prompt": map[string]string{"id": n.Ask, "kind": "signature"}})
		return j
	case "answer":
	default:
		return fail("not_supported")
	}
	if !on {
		return notEnabled()
	}
	if p.Answer != "accept" && p.Answer != "reject" {
		return fail("bad_answer") // never read as a yes or a no
	}
	a, found, err := loadAttempt(st, p.AuthorizeRequestID)
	if err != nil || !found || a.Done || a.Session == "" || a.Session != p.PromptID {
		return fail("no_such_prompt")
	}
	yes := p.Answer == "accept"
	raw, ok := call(b, opSignature, map[string]any{"id": a.Session, "accepted": yes})
	if ok && errCode(raw) == "" {
		return []byte(`{"ok":true}`)
	}
	// A repeat, a lost answer, or 80 s are over: what did Dojo take?
	var s sessionState
	if _, ok := readOp(b, opSessionGet, a.Session, &s); ok {
		switch s.Status {
		case sSigAccepted, sCaptured, sAuthorized:
			if yes {
				return []byte(`{"ok":true}`)
			}
			return fail("too_late")
		case sSigReject:
			if !yes {
				return []byte(`{"ok":true}`)
			}
			return fail("too_late")
		}
	}
	return fail("not_confirmed")
}
