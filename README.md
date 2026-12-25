# ut-plugin-payment-dojo

Dojo card machines as a Universal Till payment method, through Dojo's Pay at Counter API (payment intents + terminal sessions).

- **No secret on the till.** The plugin holds no Dojo key and makes no HTTP call of its own. Every call is `payment_provider_call("dojo", op)` to the Universal Till cloud, which keeps the shop's API key sealed and talks to `api.dojo.tech`. The shop pastes its key in my.universaltill.com, never on the till.
- **Hooks:** `payment.dojo.authorize` (blocking), `.requested`, `.refund`, `.readers`, `.cancel`, `.status`, `.prompt`, `.receipt`, `.capture`, `.release`, and `ui.view.ask` / `ui.action.ask` for the connection card in Settings, Payments, Card readers.
- **Unknown outcome is never a decline.** A lost reply, an expired session or a signature step still open becomes `outcome_unknown` ("check payment"); a retry for the same sale settles the same Dojo session and never charges twice.
- **Refunds** go back to the original payment (`POST /payment-intents/{id}/refunds`), every leg checked before any is sent.
- **A refund whose answer was lost** stays open. If Dojo shows no money for it, the same amount again sends it, and it is paid once. If Dojo does show money, nothing is sent again (Dojo does not say how long it remembers a refund key), and no other refund of that payment, or of another card in the same sale, is sent either, whatever its amount (`refund_not_sent`; do not pay cash on top): look in Dojo's portal and close it at Payments needing attention.
- **A refund that was never made does not block for ever** (v0.2.1). Without a manager's decision another amount, or a refund to another card of the sale, is sent once ten minutes have passed since the first was last tried and Dojo still shows exactly the total from before it. If Dojo gives no refunded total (missing or null), it stays blocked. Dojo has no "pending" for a refund, so a refund that shows later than that cannot be seen.
- **What frees a payment whose refund was made** (v0.2.1): the manager's decision *Refunded*, or the till having booked everything Dojo shows (`refunded_amount`). *Not refunded* is asked at Dojo on every refund that carries it: it frees the payment only when Dojo shows no money that the till has not booked, says the total at all, and the first request is two minutes old. Till v0.45.1 and older send neither the decision nor the amount, so there the rest of a refund that was made has to be refunded in Dojo's portal. A refund that v0.2.0 left open names no sale: it counts for another card only when the till names its payment too. No released till sends them on 2026-12-25 (universal-till PR 3139 and its follow-up).
- **New functions are off** (hidden setting `dojo_capabilities_preview`): signature question, holds, slip text, typed TID, tips on the machine. See `docs/capability-matrix.md`.
- **Receipts** print from the till. Only the card scheme, the last four digits, how the card was read and the auth code are used.
- **No release** while `RELEASE_HOLD` exists: merging cannot publish the plugin.
- **GB only** for now. **Not certified.** Nothing here claims Dojo certification.

Status: tested only against an in-repo fake Dojo built from the published API (`src/fakedojo_test.go`); never run against Dojo. Open points are listed as questions in `docs/capability-matrix.md`.

Build: `scripts/build.sh`. Test: `go test ./...`. Gate: `scripts/validate.sh`, `scripts/validate.test.sh`, `scripts/release-allowed.test.sh`, `scripts/guard-plugin-i18n.sh`. Local debug bundle: `scripts/dev-bundle.sh`.
