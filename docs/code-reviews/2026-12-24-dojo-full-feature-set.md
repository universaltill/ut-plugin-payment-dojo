# Review record: Dojo, the full feature set (ut-docs#8546; #8574 to #8580)

**Independent review: pending.** Everything here is **tested only against a fake** built from Dojo's published documents. No call was made to Dojo, sandbox or live.

## What changed

- **Sales of unknown outcome** (#8575). An earlier call of the same sale is settled before anything else. No refusal of a repeat frees the sale. The record is written and read back
  before a session is asked for; without it nothing is sent. One file per payment, so two sales at once cannot lose a record. New: `payment.dojo.cancel`, `payment.dojo.status`, and a wait of
  285 seconds where the till supports it (30 seconds as before where it does not).
- **Refunds** (#8576). One record per refund. A repeat looks first; no refusal of a repeat frees the refund; the same amount again after a lost answer is sent only while Dojo shows no money for the first, and then carries its key; split refunds that stop halfway say
  `refund_partial` and the repeat sends only the rest. Only codes on the contract's fixed list are sent (ut-docs PR 8775).
- **Off by default** (`dojo_capabilities_preview`): typed TID (#8574), slip text and signature question (#8578), tip screen (#8579), holds with capture and release (#8577).
- **No way in at all**: refund on the machine (matched) and raising a hold. The till has no seam, the manifest has no relay op.
- **Not built, on purpose**: Dojo's `UnlinkedRefund` (any amount to any card). `POST /terminal-sessions` carries `sessionType` `Sale` and the payment intent, nothing else.
- `binding_mismatch` from the cloud's refund check is `refund_not_sent` on a first try and stays unknown on a repeat.
- **Closed relay bodies** (ut-docs#8548): every op with a body lists its fields, `sessionType` is pinned to `Sale`, `captureMode` to `Auto`. Holds and tips have their own ops. The cloud parser of commit 47c81b383 and a Dojo copy of its parity test pass; the manifest before this change failed ("a refund body needs body_fields").
- **`not_charged: true`** on a decline when Dojo's intent is open, has no capture, and every session on it was declined or cancelled. One more read per declined sale. Left out for a second intent of the same sale, a refused signature, and when the intent cannot be read.
- **Merging cannot publish.** Before, a merge with a new version tagged itself and uploaded an unapproved release. `RELEASE_HOLD` now stops tag, GitHub release and upload. Approval was already
  off (`AUTO_APPROVE=false`, read with `gh variable list`).
- `docs/capability-matrix.md`, `docs/webhooks-design.md` (#8580, design only).
- **Review of PR 2, first round** (all as new commits, failing test first): no repeat once money shows; `cancelled` and `not_found` never after a session request that may have been sent; `closed_refunds` read; `min_pos_version` 0.45.1; capture and reversal on the main till only and kept out of the seed list; the release-hold test checks the exact steps and runs the hold step (four workflow mutants killed);
  a decline stands only on a `Created` intent; Dojo's terminal id example `tm_sandbox_amxm22C23` is carried; status waits while the intent is being created. Five questions added (17 to 21).
- **Follow-up (branch `fix/8546-refund-repeat-wait`)**: no same-key repeat within two minutes of the first send; tests that a manager's decision never changes a finished part and that "not refunded" is stored as void. Red: `0s after: got "", 1 sent`. Independent review: pending.

## Risks for the reviewer

1. **A repeat is sent again only while Dojo shows no money beyond the record's starting point** (`refund.go`, `send`). It waits two minutes after the first send (`repeatWait`, follow-up of the review), then relies on `refundedAmount` showing the refund by then (question 2). If it lags, a repeat with a key Dojo forgot could pay twice. The one-hour key trust of the first version is gone (review finding 1: 600 for 300 when Dojo forgot the key).
2. **Money nobody here booked** (another till, Dojo's portal) stops a refund of the same or a smaller amount (`refund_not_sent`). Safe, but after a large refund in the portal a small one from the till is refused; the way out is the portal.
3. **An open refund of another amount** blocks until Dojo shows it, however long that takes. The way out for the cashier: refund the first amount again; it is paid once.
4. **`not_found`** (`status.go`) is said only when the record shows that no session was asked for and the authorize is over. After a lost session request the next Pay still asks for a session on the same intent when the history shows none; a live one should make Dojo answer 409 (question 20), and a refused repeat stays unknown.
5. **A capture whose request never arrived** stays unknown for ever and a manager must close it. Sending it again could capture twice: Dojo has no key for it.
6. **`Declined` and `Canceled` of a session are believed** without reading the intent. Dojo's go-live list does the same.
7. **Wait of 285 seconds**: how long a Dojo session itself waits is not documented. It cancels 45 seconds before the end.
8. **Card details**: scheme, last four digits, entry mode, verification and auth code are read now, for the receipt. The masked number, name and expiry are dropped in the translation layer. No TID in a log or record.
9. **Manifest**: new permission `blob:own`, entry `hold`, six hooks, five relay ops, closed bodies. The changed connect block waits for review in the cloud. ut-cloud needs the five new ops in its seed, on top of the branch of ut-docs#8548.
10. **An intent we asked Dojo to cancel, whose cancel answer was lost, after a sale of unknown outcome**: Dojo then answers 404 and the sale stays unknown until a manager closes it. Safe, but a dead end for that sale.
11. **A lost refund that Dojo did make stays unknown** with the cloud's refund check (ut-docs#8548): it never passes on a repeat for Dojo. A manager closes it. Safe, but more work for the shop than the plugin alone would need.
12. **universal-till #3124 must be merged first**: until then the till refuses every Dojo refund.

## Tests

`go test ./...` (host), the real module on a fake host (`wasm_test.go`), `GOOS=wasip1 go vet`, `validate.sh`, `validate.test.sh`, `release-allowed.test.sh`, `guard-plugin-i18n.sh`, `check-version-bump.test.sh`.

Written first and red on the old code:

```
no reader: the first payment is still unknown, got {approved:false ... reason:reader_not_bound}
the first payment was declined: that is the answer, got {... reason:outcome_unknown}
refuse: approved without a record: {approved:true ...}
Dojo refuses the repeat: want outcome_unknown, got "refund_denied"
drop: refunded without a record
300 once, got 600
got "refund_denied", 1000                       (a full refund with a lost answer)
{amount:300 booked:0 want:refund_not_sent}: got ""
got "", 1 sent, 600 refunded                    (review: Dojo forgot the key)
the session is live on the machine: {... reason:cancelled ...}
status: map[outcome:not_found]                  (a live session the history does not list)
not_refunded: got "refund_not_sent", 0          (closed_refunds not read)
Declined, captured: {... reason:card_declined ...}
tm_sandbox_amxm22C23: "" false
got "", 200                                     (one payment listed twice: 400 asked, 200 paid, told as refunded)
a machine asks for 500 on a sale of 400 (1 sessions)
(binding_mismatch) got "invalid_refund_amount"
broker.go can build a refund to any card
FAIL [publish.sh refuses before it uploads]
```

The last money fault (500 on a sale of 400) was in this branch until the mutation run pointed at it: the basket changed after an unknown answer, and the cancel of the old intent was not confirmed.

The tests of the new hooks (cancel, status, signature, receipt, tips, TID, holds, refunds on the machine) were written **after** the code; the mutations below stand in for the red run.

**Mutations:** 81 checks on the money paths taken out one at a time, each killed only by a named failing test, with an unchanged copy as the control. 80 are killed. One survives and changes nothing: `if !o.approved && o.proved` before `nothingTaken()`, which asks Dojo for the whole proof itself.
The first run said "73 of 73 killed" and was worthless: a missing `go.sum` in the copy made every run fail. The second, real run left about 20 survivors; `mutation_test.go` holds the tests that followed, and one of them found the wrong-amount fault above.

**Not run:** Dojo's sandbox, a real machine, a real till with this plugin, core with the new hooks (they are not merged), the marketplace scan.
