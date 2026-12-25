# Dojo: what it offers, what is built, what is proven

State of 24 December 2026, plugin 0.2.1 (epic ut-docs#8546). Sources: Dojo's OpenAPI document of 27 February 2026
(<https://docs.dojo.tech/api>) and the pages named in the table, all under <https://docs.dojo.tech>. PAC = `/payments/accept-payments/in-person-payments/pay-at-counter`.

**Nothing here has met Dojo.** "Fake" means: tested only against `src/fakedojo_test.go`, a fake built from those pages.
"Preview" means: off until the hidden setting `dojo_capabilities_preview` is `true`.

| Function | Dojo offers (page) | Built | On in a shop | Proof | Missing for use |
|---|---|---|---|---|---|
| Sale on the machine | payment intent + terminal session `Sale` (PAC) | yes | yes | fake | partner ids, sandbox test |
| Cancel | `PUT /terminal-sessions/{id}/cancel`, only before the card is presented (PAC, terminals) | yes, `payment.dojo.cancel` | yes | fake | |
| Longer wait | session `expireAt` moves; length not documented | yes, 285 s declared | yes | fake | till with `authorize_wait_seconds`; otherwise 30 s as before |
| Proof that nothing was charged (`not_charged`) | read the intent: open, no capture, every session declined or cancelled (PAC go-live list) | yes, on a decline of the only intent of the sale | yes | fake | core with ut-docs PR 8775 |
| What happened to a payment | read session, then intent (PAC go-live list) | yes, `payment.dojo.status` | yes | fake | universal-till #3136 |
| Result cannot be confirmed (`Expired`) | "check the machine" (PAC go-live list) | `outcome_unknown`, never charged again | yes | fake | |
| Refund, full and part | `POST /payment-intents/{id}/refunds`, `idempotencyKey` required | yes | yes | fake | **universal-till #3124**: until then the till refuses every Dojo refund (`foreign_payment`) |
| Refund of a split payment | one call per payment | yes | yes | fake | same |
| Refund to the card, matched | session `MatchedRefund` (PAC, refunds) | logic only, no way to reach it | no | fake | till seam `.refund_card`; relay op `session_refund_matched` |
| Refund without a payment | session `UnlinkedRefund`: any amount to any card | **not built, on purpose**: a refund always names the original payment | no | a test keeps it out of the code | an owner decision would come first |
| Machine list, state | `GET /terminals` (PAC, terminals) | yes | yes | fake | |
| Machine by TID | TID in the list ("8-digit identifier printed on receipts"); no lookup by TID documented | yes: type the TID as the reader | preview | fake | |
| Machine messages (`notificationEvents`) | 11 kinds (API, TerminalSessionNotificationType) | only "on the machine", "not on the machine", "cancelling" | yes | fake | the till knows three words |
| Signature check | `PUT /terminal-sessions/{id}/signature`; no answer in 80 s = accepted (PAC, signature verification) | yes, `payment.dojo.prompt` | preview | fake | the hook in core (ut-docs#8588) |
| Slip on the till's receipt | `receipt.lines` on the session; card details on the intent | yes, `receipt_text` and `payment.dojo.receipt` | preview | fake | the hook in core (ut-docs#8590) |
| Receipt by email | `POST /payment-intents/{id}/receipt` | no | no | | the till sends no customer address to a plugin (contract, section E) |
| Tip on the machine | `config.payment.tipsAllowed`; `tipsAmount` read back | yes, setting `dojo_tips_on_machine` | preview | fake | does the machine show a tip screen? Not documented |
| Tip taken on the till | `tipsAmount` | charged inside the amount | yes | fake | the relay op has no tip pointer for Dojo, so Dojo's reports do not show it as a tip |
| Tip choices on the machine | nothing found in the API | no | no | | |
| Pre-authorisation | `captureMode: Manual`, `autoExpireIn` under 7 days (PAC, pre-authorisation) | yes, entry flag `hold` | preview | fake | holds in core (ut-docs#8590) |
| Capture whose request never arrived | no key for a capture; no list of attempts | stays unknown, never sent again | with a hold | fake | **a manager path in core**: look in Dojo's portal, then mark it captured or not; until then the hold stays open and the sale unknown |
| Capture, full and part | `POST /payment-intents/{id}/captures`; no idempotency key | yes, sent once, then only read | with a hold | fake | same; the cloud does not check the amount of this op |
| Release | `POST /payment-intents/{id}/reversal` | yes | with a hold | fake | same |
| Raise a hold | `POST /payment-intents/{id}/amount`, new total | logic only, no way to reach it | no | fake | till seam `.increment`; relay op `intent_amount`; Dojo's pages contradict each other |
| Webhooks | payment intent and terminal session events, signed | design only: [webhooks-design.md](webhooks-design.md) | no | | listener in the cloud, an ADR |
| Pay by link, card on file, online payments, Tap to Pay on a phone | separate products (`/payments`, `/tap-to-pay`) | no | no | | not part of the card machine plugin |
| Settlements, payouts, disputes | no API found | no | no | | question 15 |

## Seams missing outside this repository

1. **universal-till #3124** (refund reference in the URL). Without it no Dojo refund leaves the till.
2. **universal-till**: hooks `.prompt`, `.receipt`, `.capture`, `.release` and entry `hold` of the payment contract (ut-docs PR 8775, Proposed); `.status` is in #3136.
3. **universal-till**: for a provider connected with an API key nothing sets `credential_source`, so the Dojo card says "not connected" for a connected shop.
4. **ut-cloud relay parser**: a query name must match `^[a-z][a-z0-9_]{0,31}$`; Dojo's is `returnCanceled`. So a cancelled intent looks like one that does not exist. The plugin trusts that 404 only when it cancelled the intent itself.
5. **ut-cloud relay binding**: no check for the amount of a capture (its body holds no currency), and no tip pointer for Dojo.
6. **Contract**: `.refund_card`, `.increment` ("later work"), more words for the waiting panel.

7. **ut-cloud seed** (branch of ut-docs#8548) may take three ops from this manifest, body lists and pins included: `intent_create_tips`, `intent_create_hold`, `session_signature`.
   **Not `intent_capture` and `intent_reversal`** (role `main` only in the manifest): they carry no binding, and Dojo reverses a captured payment on the same day, so a till could send a sale back with no refund check.
   The seed may take them only when the cloud checks, on each call, that the intent is `Authorized` with no capture.
   Until then the preview functions that need them end in `not_configured`, with nothing sent. The ops of an ordinary sale and refund equal that seed.
8. **ut-cloud refund check** (same branch): its Dojo rule has no `key_life_hours`, so it never passes on a repeat with the same key. It asks Dojo for `refundedAmount` and, after ten minutes, lets a refund go again that Dojo does not show.
   A lost refund that Dojo **does** show therefore stays unknown in the till until a manager closes it. The answer to question 1 would allow a value there. The plugin itself no longer sends a repeat once money shows: the same rule.

## Tip fields, as documented

| Field | What Dojo writes | Source |
|---|---|---|
| `amount` | "The amount intended to be collected by this payment intent **excluding** `tipsAmount` `serviceChargeAmount` and `cashbackAmount`." | API document, schema `PaymentIntent` |
| `tipsAmount` | "The tip amount."; may be null | same |
| `totalAmount` | "The total amount after applying discounts and taxes."; tips are not named; may be null | same |
| together | worked example: `amount` 1000, `tipsAmount` 200, `totalAmount` 1200, on an open (`Created`) intent | <https://docs.dojo.tech/development-resources/change-amount>, "Change tip amount" |
| `refundedAmount` | an integer in minor units, no currency; may be null | API document, schema `PaymentIntent` |

So the total holds the tip, by one example. Against it: the API document's own example answer for the tip call shows `totalAmount` 1000 and no tip, and a `Captured` payment with a tip is shown nowhere.
That a refund may include the tip is not written either. The larger of `totalAmount` and `amount + tipsAmount` is what this plugin takes too (`taken()`). It is too high only for a hold captured in part; there `captures[].amount` says what was taken.

## What the plugin sends to `POST /terminal-sessions`

Exactly `terminalId`, `details.sessionType` = `"Sale"` and `details.sale.paymentIntentId`. Holds, tips, receipts, signature and cancel need no other session type and no other field: a hold is `captureMode` `"Manual"` with
`autoExpireAction` and `autoExpireIn`, and tips are `config.payment.tipsAllowed`, all on `POST /payment-intents`, each through its own relay op with a closed body, so an ordinary sale can carry neither. So the cloud can pin `sessionType` to `Sale`.
A matched refund on the machine, if the till ever gets the seam, needs its own relay op and never this one.

Relay ops to add with seam 6 (nobody may add them before; the cloud also wants an idempotency header on a bound op, and Dojo documents none for a session):

```json
"intent_amount":           {"method": "POST", "path": "/payment-intents/{param:id}/amount", "body_max": 256, "body_fields": ["/amount/value", "/amount/currencyCode"]},
"session_refund_matched":  {"method": "POST", "path": "/terminal-sessions", "body_max": 1024, "binding": "refund", "amount": "/details/matchedRefund/amount/value",
                            "body_fields": ["/terminalId", "/details/sessionType", "/details/matchedRefund/paymentIntentId",
                                            "/details/matchedRefund/amount/value", "/details/matchedRefund/amount/currencyCode"],
                            "body_const": {"/details/sessionType": "MatchedRefund"}}
```

## First sandbox step, before `RELEASE_HOLD` goes

Two rules rest on `refundedAmount` being right after a refund, and nobody has seen that yet: a refund closed as "not
refunded" is freed after two minutes (`closedWait`), and one without a decision after ten (`openWait`), when the total has
not moved. So this comes before every other test:

1. Take a payment of 10.00. Read the intent: is `refundedAmount` 0 or null?
2. Refund 3.00 (`POST /payment-intents/{id}/refunds`). Read the intent at once, after 1, 2 and 10 minutes, and the next day.
   Write down `refundedAmount` and `status` each time.
3. Refund 2.00 more and read again in the same way: 5.00?

| Seen | Then |
|---|---|
| right in every reading from two minutes on | both rules stay |
| right later than two minutes, but within ten | raise `closedWait` well above it, keep `openWait` well above that |
| still 0, null or the old total after ten minutes, in any reading | **Stop.** Take `neverMade` out of `src/refund.go` (a refund that Dojo does not show blocks until a decision), do not free "not refunded" by this total, and keep `RELEASE_HOLD` |

## Questions for Dojo (for the mail of ut-docs#8581)

1. How long is an `idempotencyKey` remembered for a refund? Is it honoured on `POST /payment-intents`, captures, reversal and terminal sessions?
2. When a session says `Captured`, does the intent say `Captured` at the same moment? When does `refundedAmount` change after a refund?
3. Is there a list or a search of refunds, and of terminal sessions? How do we find a session when the answer to `POST /terminal-sessions` was lost?
4. `Expired`: can the customer still be charged after it? When is it final, and what does the intent say then?
5. Sale in `captureMode: Auto`: can a session stay `Authorized`, and for how long?
6. How long does a session wait for the customer? Can we set it?
7. The signature page speaks of `customerReceipt` and `merchantReceipt`, the API only of `receipt`. Which one do we get, on every sale or only with a signature? Which card details must be printed on the receipt?
8. After a rejected signature: is the money returned at once, and what does the intent say?
9. Does `config.payment.tipsAllowed` show a tip screen at Pay at Counter? Is `tipsAmount` part of `totalAmount`, and is that the most that can be refunded?
10. Can a hold from a card machine be raised? The pre-authorisation page shows `POST /amount`, the page about changing an amount allows it only for online payments.
11. After a partial capture, is the rest released at once (pre-authorisation page), or can we capture several times (API)?
12. Can an `Auto` sale be reversed on the same day, and is that better than a refund?
13. What do 409 and 429 mean for refunds, captures and reversals? Which rate limits apply to one read per second?
14. Is the order of `terminalSessionHistory` fixed?
15. Is there an API for settlements, payouts and disputes?
16. Webhooks: one secret per subscription? Does a repeated event carry the same `id`? Can card data other than a masked number arrive?
17. Does a session that still runs appear in `terminalSessionHistory` at once? The API calls it "the past events of the terminal session". Until we know, a session request whose answer was lost keeps the sale unknown.
18. Can an intent that has a declined attempt be refunded? The refund page says "no ... payment attempts, including unsuccessful".
19. Is `idempotencyKey` honoured on `POST /payment-intents`? The API names it only for refunds.
20. What does 409 on `POST /terminal-sessions` mean: the machine is busy, or an active session exists on this intent?
21. Partial capture: the pre-authorisation page says the rest is released after one partial capture, the API says "multiple partial captures can be made". Which is true for Pay at Counter?
22. Please send: `software-house-id`, `reseller-id`, a sandbox key and virtual machines for SIP0, DIP0, TIP0 and SIS0. What are the steps to go live, and must we certify matched and unlinked refunds on the machine when we use only the refund by payment?
23. Is `refundedAmount` 0 or null on a captured intent with no refund? The plugin takes null as "not known": then a refund whose answer was lost can be freed only by the decision *Refunded* or in the portal.
