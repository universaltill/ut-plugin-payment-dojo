# Dojo webhooks in the cloud: design only (ut-docs#8580)

Nothing of this is built. It belongs in ut-cloud and needs an ADR before the first line.

**What for.** A till reads the state itself while a sale runs, so webhooks are never needed for a sale. They help when the till is off:
a payment of unknown outcome is settled earlier, a refund or capture made in Dojo's portal becomes visible, and a revoked key is noticed.

**What Dojo sends** (<https://docs.dojo.tech/development-resources/webhooks>, API section Webhooks)

- Events `payment_intent.created`, `.status_updated`, `.send-receipt`; `terminal_session.created`, `.status_updated`, `.signature_verification_required`, `.notification`.
- Header `dojo-signature: sha256=…`: HMAC-SHA256 of the raw body with the subscription's secret, as hex pairs in capitals joined by `-`.
- Body: `id` (`evt_…`), `event`, `accountId`, `createdAt`, `data`. Up to 12 tries with growing pauses; terminal session events arrive in order per session.
  That a repeat carries the same `id` is not written anywhere (question 16).

**Path of an event**

1. `POST /v1/webhooks/dojo/{subscription}`. `{subscription}` is a random value that we make for each shop. It finds the shop; the body never does.
2. Read at most 64 KiB raw. Compare the signature in constant time, before any parsing. Wrong or missing: 401, count it, store nothing.
3. Keep only: event name, id of the payment intent or session, status, time. Never the body: it can hold a masked card number and a name.
4. Store once per (tenant, event `id`) and answer 200 at once. The work happens afterwards.
5. The event is a **hint, never a proof**. The worker reads the intent through the shop's own key (relay op `intent_get`) and uses only that answer. So a forged, late or repeated event can do no harm.
6. The till hears "look at this payment again" through the existing fleet link and asks `payment.dojo.status`. The cloud never tells the till "paid".

**Subscription and secret.** Created by the cloud when the shop connects its key, with the events above; the secret is sealed like the key. To rotate: add a new
secret, accept both, then remove the old one. On Disconnect the subscription is deleted first, then the key.

**Isolation.** Every query carries the tenant. The table keeps rows for 30 days. A test shop has its own subscription; a test event never reaches a live shop.

**Tests to write first.** Wrong signature, changed body, signature in small letters, repeat, order reversed, event of another shop's payment, 1 MiB body, key revoked, Dojo down while the
worker reads, and no card data in the table or the log.

**Open.** Questions 1, 4 and 16 in [capability-matrix.md](capability-matrix.md); who sees a refund that was made in Dojo's portal (it is not in the till's books).
