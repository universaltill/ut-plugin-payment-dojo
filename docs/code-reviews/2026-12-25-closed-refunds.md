# Review record: a refund closed as "not refunded" is asked at Dojo (v0.2.1)

**Independent review: approved at `7c85f23` with findings D1 to D4 (below), all closed in this PR; those changes are not reviewed yet.** Findings H1 and M1 of the review of ut-docs PR 8818. Contract: ut-docs `reference/payment-provider-contract.md` at `39506191c`. Tested only against the in-repo fake Dojo; never against Dojo.

## The fault

`applyClosed` dropped the old refund as soon as a manager said "not refunded", before Dojo was asked. The check after it compared only when the till sent `refunded_amount`, and only for a new refund that was not larger.

| Older refund of 3.00 | New one | v0.2.0 | v0.2.1 |
|---|---|---|---|
| made, "not refunded", `refunded_amount` absent | 3.00 | **6.00 paid** | not sent |
| made, "not refunded", `refunded_amount` 0 | 4.00 | **7.00 paid** | not sent |
| made, "not refunded", on another payment of the sale | 1.00 | **sent** | not sent |
| made, "not refunded", no record of it | 4.00 | **sent** | not sent |
| `refundedAmount` null | any | **sent** | not sent |
| made, no decision | 3.00 | unknown | not sent |
| made, no decision | 4.00 | **7.00 paid** | not sent |
| made, "refunded" or booked | any | sent | sent |
| not made, "not refunded" | any | sent | sent, from two minutes after the request |

## What changed

- `src/refund.go`: `closedNotMade` runs before anything is sent, on every call that carries the decision, over all payments of the old refund (or of the sale, without a record). Dojo has no list of refunds, only one total per payment, so money that neither the till's bookings nor our own finished refunds explain counts as made.
- `settleOthers`: a new refund does not close an older one that Dojo shows as made. Before, another amount went out beside it, and the same amount answered "unknown" although nothing was sent for it. The state `shown` is gone (never released).
- `refundedAmount` null or left out is "not known", also for a repeat of the same refund.

## Findings of the review

| | Before | Now |
|---|---|---|
| D1: 3.00 made on card 1, no decision, then 3.00 to card 2 of the same sale | sent, 6.00 paid | not sent; a record keeps its sale (`rs-` index) |
| D2: the clock was ahead at the first refund and was put right | blocked until the clock got there | the time becomes now, then the normal wait |
| D3: a refund closed as "refunded" by a manager | its amount explained money at Dojo | only a refund with Dojo's own id does |
| D4: never made, no decision, another amount | refused without end | sent after ten minutes, only when Dojo's total is the one from before; null or missing total: refused, and the log says so |

- A split refund that was never made is freed the same way, part by part.
- A refund with nothing older open makes the same three calls as before (look, refund, look). A test counts them.
- After such a release the old refund's own repeat stays "unknown" and sends nothing.
- A record of v0.2.0 names no sale. It counts on its own payment, and on another card only when the till names its payment. Otherwise it is taken for another sale's, which must not be stopped.

Red before the change (extract):

```
0s later: told "", 300 paid                                  (D1)
"not_refunded" 400, after the wait: "refund_not_sent", 0     (D2)
rf-2 was made: "", 300 paid                                  (D3)
after the wait: "refund_not_sent", 0                         (D4)
split, made false: "refund_not_sent", 0 and 0                (D4, split)
```

New tests also for the two surviving mutants: the booked amount on a reversal, and two decisions about one refund in both orders. Mutations of the new lines: 29; two survive and change nothing that is sent.

## PR 3 of this repository (`repeatWait`): merge recipe

PR 3 (head 84f4ce2) is left as it is. Whoever merges it after this one:

1. The Go code merges by itself. Only `CLAUDE.md` conflicts, in the paragraph "Refunds": take this PR's text, and in its sentence about a repeat put back "only from two minutes after its first send (`repeatWait`)".
2. In `src/followup_test.go`, `TestADecisionNeverChangesAFinishedPart`: add `r.later()` after `r.b.hook = nil`. The decision comes in the same second as the request there, which is too early now.
3. Raise PR 3's version above 0.2.1.
4. Run `go test ./...`. Tried on 2026-12-25 with these steps: all tests of both pass.

## Risks for the reviewer

1. If Dojo answers `refundedAmount` null when nothing was refunded, "not refunded" never frees a payment (new question in `docs/capability-matrix.md`).
2. If `refundedAmount` lags by more than two minutes ("not refunded") or ten (no decision), a refund that was made looks as if it was not, and a new one is paid beside it. Not proven against Dojo. The first sandbox step proves it before `RELEASE_HOLD` goes, with a stop rule (`docs/capability-matrix.md`, "First sandbox step").
3. A refund made in Dojo's portal and not booked blocks after "not refunded", as the contract says.
4. Till v0.45.1 cannot free a payment after "Mark as handled" (README).

## Tests

Red before the change (extract):

```
made, not refunded, same amount, booked absent, try 1: told "" with 600 paid, want "refund_not_sent" with 300
made, not refunded, larger, booked 0, try 1: told "" with 700 paid, want "refund_not_sent" with 300
made, no decision, larger, try 1: told "" with 700 paid, want "refund_not_sent" with 300
another payment: "", 100
{shown:300 booked:[] want:refund_not_sent}: ""
made true, not refunded: ""   (refundedAmount null)
```

Mutations: 23 of the first change's lines. Survivors change nothing that is sent.

Older tests that pinned the old rule were changed (`refund_unknown_test.go`, `review_test.go`).

Not run: Dojo, sandbox or live; a till with `closed_refunds`.

`RELEASE_HOLD` stays: merging publishes nothing.
