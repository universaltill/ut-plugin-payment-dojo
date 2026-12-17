# ut-plugin-payment-dojo

Dojo card machines as a Universal Till payment method, through Dojo's Pay at Counter API (payment intents + terminal sessions).

- **No secret on the till.** The plugin holds no Dojo key, has one setting only (`credential_source`, written by core) and makes no HTTP call of its own. Every call is `payment_provider_call("dojo", op)` to the Universal Till cloud, which keeps the shop's API key sealed and talks to `api.dojo.tech`. The shop pastes its key in my.universaltill.com, never on the till.
- **Hooks:** `payment.dojo.authorize` (blocking), `.requested`, `.refund`, `.readers` (`list` and `state`), and `ui.view.ask` / `ui.action.ask` for the connection card in Settings, Payments, Card readers.
- **Unknown outcome is never a decline.** A lost reply, an expired session or a signature step still open becomes `outcome_unknown` ("check payment"); a retry for the same sale settles the same Dojo session and never charges twice.
- **Refunds** go back to the original payment (`POST /payment-intents/{id}/refunds`), every leg checked before any is sent.
- **Receipts** print from the till. No card data is ever seen.
- **GB only** for now. **Not certified.** Nothing here claims Dojo certification.

Status: local debug build, tested only against an in-repo fake Dojo built from the published API (`src/fakedojo_test.go`); never run against Dojo. Everything unverified is marked `[U]` in CLAUDE.md.

Build: `scripts/build.sh`. Test: `go test ./...`. Gate: `scripts/validate.sh`, `scripts/guard-plugin-i18n.sh`. Local debug bundle: `scripts/dev-bundle.sh`.
