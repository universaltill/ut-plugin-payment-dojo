package main

// Findings of the review of PR 2 (2026-12-24), each written as a test first.

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

// 1. Dojo does not say how long it keeps a refund key. When the money shows,
// a repeat is never sent: Dojo may have forgotten the key.
func TestARepeatIsNotSentOnceMoneyShows(t *testing.T) {
	r, pi := lost(t, true)
	r.f.refunds = map[string]string{} // Dojo forgot the key at once
	r.clk.t = r.clk.t.Add(time.Minute)
	n := r.refundPosts()
	if _, reason := r.refund("rf-1", one(pi, 300, 1000, 0)); reason != declineUnknown || r.refundPosts() != n || r.refunded(pi) != 300 {
		t.Fatalf("got %q, %d sent, %d refunded", reason, r.refundPosts()-n, r.refunded(pi))
	}
	r.f.refunds = map[string]string{}
	if _, reason := r.refund("rf-2", one(pi, 300, 1000, 0)); reason != declineNotSent || r.refundPosts() != n || r.refunded(pi) != 300 {
		t.Fatalf("the same amount under a new id: %q, %d refunded", reason, r.refunded(pi))
	}
}

// 2. terminalSessionHistory may not list a session that still runs.
func TestASessionTheHistoryDoesNotShowIsNeitherCancelledNorNotFound(t *testing.T) {
	r := newRig(t)
	r.f.hideLive = true
	r.f.nextScript = []string{"Initiated"}
	r.b.lose, r.b.loseN = opSessionCreate, 1
	if o := r.pay("evt-1", refOK, 500, "GBP"); o.reason != declineUnknown {
		t.Fatalf("setup: %+v", o)
	}
	if m := r.status(t, "evt-1", 500); m["outcome"] != "pending" {
		t.Errorf("status: %v", m)
	}
	r.clk.t = r.clk.t.Add(time.Hour) // the authorize is long over
	if m := r.status(t, "evt-1", 500); m["outcome"] != "pending" {
		t.Errorf("status an hour later: %v", m)
	}
	markCancel(r.st, r.clk, "evt-1")
	if o := r.pay("evt-1", refOK, 500, "GBP"); o.reason != declineUnknown || o.notCharged {
		t.Errorf("the session is live on the machine: %+v", o)
	}
}

// 3. A manager closed an unknown refund: the next refund carries the decision.
func TestARefundAManagerClosedNoLongerBlocks(t *testing.T) {
	for decision, booked := range map[string]int64{"not_refunded": 0, "refunded": 300} {
		r, pi := lost(t, false)
		r.clk.t = r.clk.t.Add(30 * 24 * time.Hour)
		p := one(pi, 200, 1000, booked)
		if _, reason := r.refund("rf-2", p); reason != declineNotSent {
			t.Fatalf("%s: setup: %q", decision, reason)
		}
		p.ClosedRefunds = []closedRefund{{RefundID: "rf-1", Decision: decision}, {RefundID: "rf-x", Decision: "refunded"}}
		if _, reason := r.refund("rf-3", p); reason != "" || r.refunded(pi) != 200 {
			t.Errorf("%s: got %q, %d", decision, reason, r.refunded(pi))
		}
	}
	// No decision, a word we do not know: nothing changes.
	r, pi := lost(t, false)
	p := one(pi, 200, 1000, 0)
	p.ClosedRefunds = []closedRefund{{RefundID: "rf-1", Decision: "handled"}}
	if _, reason := r.refund("rf-2", p); reason != declineNotSent {
		t.Errorf("got %q", reason)
	}
}

// 4 and 5: the manifest.
func TestManifestNeedsTheTillWithTheRefundFixAndKeepsHoldOpsOnTheMainTill(t *testing.T) {
	raw, _ := os.ReadFile("../manifest.json")
	var m struct {
		Min     string `json:"min_pos_version"`
		Connect struct {
			Relay map[string]struct {
				Roles []string `json:"roles"`
			} `json:"relay"`
		} `json:"connect"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m.Min != "0.45.1" {
		t.Errorf("min_pos_version %q: 0.45.1 is the first till with universal-till #3124", m.Min)
	}
	for _, op := range []string{opCapture, opReversal} {
		if r := m.Connect.Relay[op].Roles; len(r) != 1 || r[0] != "main" {
			t.Errorf("%s: roles %v", op, r)
		}
	}
}

// 7. A decline is believed only when the intent is still open.
func TestADeclineOnAnIntentThatTookMoneyIsUnknown(t *testing.T) {
	for _, script := range []string{"Declined", "Canceled"} {
		for name, change := range map[string]func(*fIntent){
			"captured":   func(in *fIntent) { in.Status = "Captured" },
			"authorized": func(in *fIntent) { in.Status = "Authorized" },
		} {
			r := newRig(t)
			r.f.nextScript = []string{"Initiated", script}
			onDecline(r, change)
			if o := r.pay("a", refOK, 500, "GBP"); o.approved || o.reason != declineUnknown {
				t.Errorf("%s, %s: %+v", script, name, o)
			}
		}
	}
	r := newRig(t)
	r.f.nextScript = []string{"Initiated", "Declined"}
	r.b.after = func(op string) {
		if op == opSessionGet {
			r.b.drop = map[string]int{opIntentGet: 9}
		}
	}
	if o := r.pay("a", refOK, 500, "GBP"); o.reason != declineUnknown {
		t.Errorf("intent not readable: %+v", o)
	}
}

func TestAnExpiredSessionNeverCountsForNotCharged(t *testing.T) {
	r := newRig(t)
	r.f.nextScript = []string{"Initiated", "Declined"}
	onDecline(r, func(in *fIntent) {
		if len(in.Sessions) == 1 {
			r.f.sessions["ts_e"] = &fSession{ID: "ts_e", Status: "Expired"}
			in.Sessions = append(in.Sessions, "ts_e")
		}
	})
	if o := r.pay("a", refOK, 500, "GBP"); o.notCharged {
		t.Errorf("got %+v", o)
	}
}

func TestTwoCandidateSessionsAreUnknown(t *testing.T) {
	r := newRig(t)
	r.b.lose, r.b.loseN = opSessionCreate, 1
	r.b.after = func(op string) {
		if op != opSessionCreate {
			return
		}
		r.b.after = nil
		for _, in := range r.f.intents {
			r.f.sessions["ts_2"] = &fSession{ID: "ts_2", Status: "Initiated", Script: []string{"Captured"}}
			in.Sessions = append(in.Sessions, "ts_2")
		}
	}
	if o := r.pay("a", refOK, 500, "GBP"); o.approved || o.reason != declineUnknown {
		t.Errorf("got %+v", o)
	}
}

// Dojo's own example of a terminal id: tm_sandbox_amxm22C23.
func TestDojosOwnTerminalIdExample(t *testing.T) {
	for term, ref := range map[string]string{"tm_sandbox_amxm22C23": "ds_amxm22C23", "tm_AbC123": "dt_AbC123"} {
		got, ok := readerRef(term)
		back, ok2 := dojoTerminal(got)
		if !ok || !ok2 || got != ref || back != term || !validRegistryID(got) {
			t.Errorf("%s: %q %v, back %q %v", term, got, ok, back, ok2)
		}
	}
	for _, bad := range []string{"tm_", "tm_a-b", "tm_sandbox_", "xx_abc", "tm_" + string(make([]byte, 0)) + "a/b"} {
		if _, ok := readerRef(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

// While the authorize still creates the intent, nothing proves "not found".
func TestStatusWhileTheIntentIsBeingCreated(t *testing.T) {
	r := newRig(t)
	var m map[string]any
	r.b.hook = func(op string) {
		if op == opIntentCreate && m == nil {
			m = r.status(t, "a", 500)
		}
	}
	_ = r.pay("a", refOK, 500, "GBP")
	if m["outcome"] != "pending" {
		t.Errorf("got %v", m)
	}
}
