package main

// The plugin's own records, one file (blob:own) per payment or refund, so two
// plugin calls at the same moment never overwrite each other's record. A
// record that decides over money is written AND read back before Dojo is
// asked; without it nothing is sent.
//
//	at-<h>      one authorize event (authorize.go)
//	pn-<h>      the note of an authorize that is running (notes.go)
//	cx-<h>      the cashier asked to cancel this authorize (notes.go)
//	rf-<h>      one refund (refundstore.go); ri-<payment>-<h> finds it by payment
//	hc-<h>      capture or release of one hold (holds.go)
//
// <h> is a hash: event ids are long and contain ':'.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// blobStore is the blob:own file store (ADR-0121). get reports found=false for
// "no such blob" and an error for anything else.
type blobStore interface {
	get(name string) (data []byte, found bool, err error)
	put(name string, b []byte) error
	del(name string) error // no error when there is no such blob
	list() ([]string, error)
}

// blobNames reads the host's blob_list answer: [{"name":...,"size":N},...].
func blobNames(raw []byte) ([]string, error) {
	var l []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &l); err != nil {
		return nil, fmt.Errorf("blob_list: %v", err)
	}
	out := make([]string, len(l))
	for i, e := range l {
		out[i] = e.Name
	}
	return out, nil
}

func nameHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])[:40]
}

// loadFile: an error means that we do not know whether there is a record.
func loadFile(st blobStore, name string, into any) (found bool, err error) {
	b, found, err := st.get(name)
	if err != nil || !found {
		return false, err
	}
	if err := json.Unmarshal(b, into); err != nil {
		return false, fmt.Errorf("unreadable record: %v", err)
	}
	return true, nil
}

// saveFile writes v and reads it back.
func saveFile(st blobStore, name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return putChecked(st, name, b)
}

func putChecked(st blobStore, name string, b []byte) error {
	if err := st.put(name, b); err != nil {
		return err
	}
	cur, found, err := st.get(name)
	if err != nil || !found || !bytes.Equal(cur, b) {
		return errors.Join(err, errors.New("the record does not read back"))
	}
	return nil
}

const (
	pruneAbove = 300 // files of one kind before the oldest finished ones are looked at
	pruneReads = 120 // files read per clean-up: a payment is waiting
)

// prune deletes finished records of one kind that are older than keep, once
// there are many. A record that is still open is never deleted. Best effort.
func prune(st blobStore, prefix string, now time.Time, keep time.Duration) {
	names, err := st.list()
	if err != nil {
		return
	}
	var mine []string
	for _, n := range names {
		if strings.HasPrefix(n, prefix) {
			mine = append(mine, n)
		}
	}
	if len(mine) <= pruneAbove {
		return
	}
	// Start somewhere else each time, so open records cannot hide old ones.
	at := int(now.Unix() % int64(len(mine)))
	for i := range min(pruneReads, len(mine)) {
		n := mine[(at+i)%len(mine)]
		var r struct {
			At   int64    `json:"at"`
			Done bool     `json:"d"`
			Refs []string `json:"refs"`
			Sale string   `json:"sale"`
		}
		if ok, err := loadFile(st, n, &r); err != nil || !ok || !r.Done || now.Sub(time.Unix(r.At, 0)) < keep {
			continue
		}
		for _, ref := range r.Refs {
			_ = st.del(refundIndex(ref) + strings.TrimPrefix(n, prefix))
		}
		if r.Sale != "" {
			_ = st.del(saleIndex(r.Sale) + strings.TrimPrefix(n, prefix))
		}
		_ = st.del(n)
	}
}
