package main

// The card lines of a Dojo payment for the till's own receipt (ut-docs#8578).
// Two sources: the slip Dojo sends with a terminal session (receipt.lines, API
// schema TerminalSessionReceipt) and the card details of the payment intent.
// Dojo's masked card number, cardholder name and expiry date are never read.
// The lines hold Dojo's own words and codes, no sentence of ours: there is
// nothing to translate.
//
// [U] The signature page speaks of customerReceipt and merchantReceipt, the
// API schema knows only receipt. Both shapes are read; a merchantReceipt is
// never put on the customer's receipt.

import (
	"encoding/json"
	"strings"
)

const maxSlip = 4096 // the contract's limit for receipt_text

type cardBlock struct {
	Scheme string `json:"scheme,omitempty"`
	Last4  string `json:"last4,omitempty"`
	Entry  string `json:"entry_mode,omitempty"`
	Verify string `json:"verification,omitempty"`
	Auth   string `json:"auth_code,omitempty"`
}

// clean keeps printable ASCII, at most n characters.
func clean(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 32 || r > 126 {
			return -1
		}
		return r
	}, s)
	return truncate(strings.TrimSpace(s), n)
}

// cardOf reads the card details of a payment intent (schema PaymentDetails).
func cardOf(m map[string]any) cardBlock {
	pd, _ := m["paymentDetails"].(map[string]any)
	card, _ := pd["card"].(map[string]any)
	b := cardBlock{Scheme: clean(str(card, "cardType"), 32), Auth: clean(str(pd, "authCode"), 16)}
	if l4 := str(card, "last4PAN"); len(l4) == 4 && strings.Trim(l4, "0123456789") == "" {
		b.Last4 = l4
	}
	if v := clean(str(card, "entryMode"), 32); v != "Unknown" {
		b.Entry = v
	}
	if v := clean(str(card, "verificationMethod"), 32); v != "None" {
		b.Verify = v
	}
	return b
}

func (b cardBlock) text() string {
	var lines []string
	head := b.Scheme
	if b.Last4 != "" {
		head = strings.TrimSpace(head + " **** " + b.Last4)
	}
	how := strings.Trim(b.Entry+" / "+b.Verify, " /")
	for _, l := range []string{head, how} {
		if l != "" {
			lines = append(lines, l)
		}
	}
	if b.Auth != "" {
		lines = append(lines, "AUTH "+b.Auth)
	}
	return strings.Join(lines, "\n")
}

// slipOf is the plain text of the slip on a terminal session, "" without one.
func slipOf(m map[string]any) string {
	r, _ := m["customerReceipt"].(map[string]any)
	if r == nil {
		r, _ = m["receipt"].(map[string]any)
	}
	lines, _ := r["lines"].([]any)
	var b strings.Builder
	for _, l := range lines {
		lm, _ := l.(map[string]any)
		text := ""
		switch str(lm, "lineType") {
		case "Text":
			t, _ := lm["text"].(map[string]any)
			text = clean(str(t, "value"), 120)
		case "SingleLineSeperator": // Dojo's spelling
			text = strings.Repeat("-", 24)
		case "DoubleLineSeperator":
			text = strings.Repeat("=", 24)
		case "NewLine":
		default: // a logo or a new kind of line
			continue
		}
		if b.Len()+len(text)+1 > maxSlip {
			return "" // half a slip is worse than none: the card details are printed instead
		}
		b.WriteString(text + "\n")
	}
	return strings.TrimSpace(b.String())
}

// receiptAnswer is payment.dojo.receipt (contract, E): read only.
func receiptAnswer(b brokerAPI, on bool, p eventPayload) []byte {
	if !on {
		return notEnabled()
	}
	var in intentState
	if _, ok := readOp(b, opIntentGet, p.TransactionRef, &in); !ok || in.Card == (cardBlock{}) {
		return []byte(`{"ok":false,"error":"not_available"}`)
	}
	j, _ := json.Marshal(map[string]any{"ok": true, "card": in.Card})
	return j
}
