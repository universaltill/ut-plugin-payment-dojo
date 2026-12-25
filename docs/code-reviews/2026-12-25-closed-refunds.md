# Review record: a refund closed as "not refunded" is asked at Dojo (v0.2.1)

**Independent review: pending.** Findings H1 and M1 of the review of ut-docs PR 8818. Contract: ut-docs `reference/payment-provider-contract.md` at `39506191c`. Tested only against the in-repo fake Dojo; never against Dojo.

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

## PR 3 of this repository (`repeatWait`)

Both are needed. PR 3 makes a repeat wait two minutes after the first send; this one is about other refunds. Tried on 2026-12-25 against its head 84f4ce2: the code merges by itself, the paragraph "Refunds" in `CLAUDE.md` needs a hand (keep both texts). One test of PR 3 needs one line: `TestADecisionNeverChangesAFinishedPart` gives the decision in the same second as the request, which is too early now (`r.later()` before the second refund). With that line all tests of both pass. Whoever merges second does both.

## Risks for the reviewer

1. If Dojo answers `refundedAmount` null when nothing was refunded, "not refunded" never frees a payment (new question in `docs/capability-matrix.md`).
2. If `refundedAmount` lags by more than two minutes, a refund that was made looks as if it was not.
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

Mutations: 23 of the new lines. Survivors change nothing that is sent (order of two decisions; decisions about the refund itself; a finished leg under two minutes old).

Older tests that pinned the old rule were changed (`refund_unknown_test.go`, `review_test.go`).

Not run: Dojo, sandbox or live; a till with `closed_refunds`.

`RELEASE_HOLD` stays: merging publishes nothing.
