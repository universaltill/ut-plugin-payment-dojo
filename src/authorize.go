package main

// payment.dojo.authorize: Dojo Pay at Counter through the relay. A sale is two
// objects: a payment intent (what is to be paid, captureMode Auto) and a
// terminal session (the machine takes the card against that intent). The flow
// creates the intent, creates a Sale session on the chosen machine, follows the
// session by polling (Dojo asks for about one read a second) and reads the
// intent back for the final word. It never declines by guess.
//
// The till kills an authorize call at 30 s (ut-docs#6304), so: poll to
// pollBudget, ask for a cancel (Dojo accepts it only before the card is
// presented, otherwise 422 and the sale goes on), re-read to hardDeadline, then
// answer unknown. A later tap of Pay for the same sale settles the same session.
//
// Statuses relied on come from the documented enum (OpenAPI 2026-02-27):
// InitiateRequested, Initiated, Authorized, Captured, CancelRequested,
// Canceled, SignatureVerificationAccepted, SignatureVerificationRejected,
// SignatureVerificationRequired, Expired, Declined. [U] None of them has met a
// real terminal yet.

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

const (
	pollBudget   = 12 * time.Second
	hardDeadline = 17 * time.Second
	pollInterval = time.Second
	relayCallMax = 15 * time.Second
	gateLimit    = 29 * time.Second

	attemptsKey = "attempts" // ONE bounded key (host cap 1,024 keys, no delete)
	// maxAttempts records fit the host's 64 KiB value cap even at their
	// largest (~370 B with maxOld finished sessions); maxAttemptBytes guards it.
	maxAttempts     = 128
	maxAttemptBytes = 56 * 1024
	maxRefLen       = 128

	declineUnknown      = "outcome_unknown"
	declineCancelled    = "cancelled"
	declineTimeout      = "reader_timeout"
	declineNoReader     = "reader_not_bound"
	declineCurrency     = "currency_unsupported"
	declineInvalidAmt   = "invalid_amount"
	declineAuthFailed   = "dojo_auth_failed"
	declineBusy         = "terminal_busy"
	declineOffline      = "reader_offline"
	declineCardDeclined = "card_declined"
)

// Session statuses (documented enum).
const (
	sCaptured   = "Captured"
	sAuthorized = "Authorized"
	sDeclined   = "Declined"
	sCanceled   = "Canceled"
	sExpired    = "Expired"
	sSigReject  = "SignatureVerificationRejected"
)

// Payment intent statuses (documented enum).
const (
	iCreated  = "Created"
	iCaptured = "Captured"
	iCanceled = "Canceled"
)

// currencyOK: the plugin is GB only (manifest countries/markets), so it
// charges GBP only. Dojo's Money schema also takes EUR; that waits until the
// owner opens another country.
func currencyOK(c string) bool {
	return strings.ToUpper(strings.TrimSpace(c)) == "GBP"
}

type outcome struct {
	approved bool
	ref      string
	auth     string
	tip      int64
	reason   string
}

func refused(reason string) outcome { return outcome{reason: reason} }

// brokerDecline maps a broker refusal. ONLY a code that proves nothing was
// started may decline; every other code (offline, failed, http_5xx, a new one)
// is outcome_unknown: the request may already be on the machine.
func brokerDecline(code string) string {
	switch code {
	case "terminal_busy":
		return declineBusy
	case "terminal_offline":
		return declineOffline
	case "unauthorized", "unauthenticated":
		return declineAuthFailed
	case "mode_mismatch":
		return "reader_mode_mismatch"
	case "not_onboarded", "not_configured", "disabled", "provider_unavailable",
		"invalid_amount", "currency_mismatch", "currency_unsupported",
		"device_role_forbidden", "device_role_unrecorded", "insecure_endpoint",
		"invalid_reader":
		return code
	}
	return declineUnknown
}

// ---- attempt records: one bounded key ----

type attempt struct {
	Event   string `json:"e"`
	Seq     int    `json:"s"`
	Intent  string `json:"i,omitempty"` // Dojo payment intent id once acknowledged
	Session string `json:"t,omitempty"` // Dojo terminal session id once acknowledged
	// Old: the sessions of this intent that already ended (declined,
	// cancelled) and were left behind; they are never adopted again.
	Old []string `json:"o,omitempty"`
	At  int64    `json:"at"`
	// Done: the sale got a final answer (approved or a proven refusal). Only
	// a done record may be dropped to make room; an unresolved one (outcome
	// unknown, money may have moved) is kept so its next tap settles it.
	Done bool `json:"d,omitempty"`
}

const maxOld = 4 // finished sessions remembered per intent; then the next try takes a fresh intent

func loadAttempts(kv kvStore) []attempt {
	var l []attempt
	_ = json.Unmarshal([]byte(kv.get(attemptsKey)), &l)
	return l
}

func findAttempt(kv kvStore, event string) (attempt, bool) {
	for _, a := range loadAttempts(kv) {
		if a.Event == event && event != "" {
			return a, true
		}
	}
	return attempt{}, false
}

func putAttempt(kv kvStore, a attempt) {
	list := make([]attempt, 0, maxAttempts+1)
	for _, o := range loadAttempts(kv) {
		if o.Event != a.Event {
			list = append(list, o)
		}
	}
	list = append(list, a)
	b, _ := json.Marshal(list)
	for len(list) > 1 && (len(list) > maxAttempts || len(b) > maxAttemptBytes) {
		list = dropOldest(list)
		b, _ = json.Marshal(list)
	}
	if err := kv.put(attemptsKey, b); err != nil {
		// Not fatal: the idempotency key is deterministic, so a retry replays.
		logf("dojo: attempt record refused: %v", err)
	}
}

// dropOldest removes the oldest done record; only when every record is
// unresolved does the oldest of those go (logged: its next tap starts again).
func dropOldest(list []attempt) []attempt {
	at := -1
	for i, o := range list[:len(list)-1] { // never the record being written
		if o.Done {
			at = i
			break
		}
	}
	if at < 0 {
		at = 0
		logf("dojo: attempt records full of unresolved sales; the oldest is forgotten")
	}
	return append(list[:at], list[at+1:]...)
}

// markDone flags the sale's record as finished, if it has one.
func markDone(kv kvStore, event string) {
	if a, ok := findAttempt(kv, event); ok && !a.Done {
		a.Done = true
		putAttempt(kv, a)
	}
}

// ---- the flow ----

type request struct {
	Event    string // the till's authorize event id (stable across a re-tap of Pay)
	Reader   string
	Amount   int64
	Currency string
}

type charger struct {
	b     brokerAPI
	clk   clock
	kv    kvStore
	req   request
	start time.Time
	old   []string // finished sessions of the current intent (attempt.Old)
	// reached: the checks passed and the sale's record was read. A refusal
	// before that (bad amount, no reader) says nothing about an earlier tap.
	reached bool
}

// save records where the sale stands.
func (c *charger) save(seq int, intent, session string) {
	putAttempt(c.kv, attempt{Event: c.req.Event, Seq: seq, Intent: intent, Session: session, Old: c.old, At: c.clk.now().Unix()})
}

// pick finds the session of this sale among the intent's sessions: one not
// already finished. ok=false: more than one candidate, so which one is ours
// cannot be told (the caller answers outcome_unknown).
func (c *charger) pick(in *intentState) (id string, ok bool) {
	for _, s := range in.Sessions {
		if hasString(c.old, s.ID) {
			continue
		}
		if id != "" {
			return "", false
		}
		id = s.ID
	}
	return id, true
}

func hasString(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func (c *charger) elapsed() time.Duration { return c.clk.now().Sub(c.start) }

// canCall: a whole relay call still fits before the till's gate kill.
func (c *charger) canCall() bool { return c.elapsed()+relayCallMax <= gateLimit }

// isLostReply: the broker could not get Dojo's answer (core's own codes).
func isLostReply(raw []byte) bool {
	switch errCode(raw) {
	case "offline", "failed", "timeout":
		return true
	}
	return strings.HasPrefix(errCode(raw), "http_5")
}

type sessionState struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

type intentState struct {
	ID       string         `json:"id"`
	Status   string         `json:"status"`
	Amount   int64          `json:"amount_minor"`
	Currency string         `json:"currency"`
	Tip      int64          `json:"tip_minor"`
	Total    int64          `json:"total_minor"`
	Refunded int64          `json:"refunded_minor"`
	Auth     string         `json:"auth_code"`
	Sessions []sessionState `json:"sessions"`
}

// get runs a read op and decodes it. nil with code "" = no usable answer.
func (c *charger) get(op, id string, into any) (code string, ok bool) {
	if !c.canCall() {
		return "", false
	}
	raw, got := call(c.b, op, map[string]string{"id": id})
	if !got {
		return "", false
	}
	if code := errCode(raw); code != "" {
		return code, false
	}
	if json.Unmarshal(raw, into) != nil {
		return "", false
	}
	return "", true
}

func (c *charger) session(id string) (*sessionState, string) {
	var s sessionState
	if code, ok := c.get(opSessionGet, id, &s); !ok || s.Status == "" {
		return nil, code
	}
	return &s, ""
}

func (c *charger) intent(id string) (*intentState, string) {
	var in intentState
	if code, ok := c.get(opIntentGet, id, &in); !ok || in.Status == "" {
		return nil, code
	}
	return &in, ""
}

// settle reads the payment intent (Dojo: "retrieve the original payment intent
// to ensure that the payment is complete") and approves only a Captured intent
// that holds exactly the sale amount and currency. Anything else is pending,
// never a decline: money may have moved (less, or more, than the sale).
func (c *charger) settle(intentID string) outcome {
	in, _ := c.intent(intentID)
	if in == nil || in.Status != iCaptured {
		return refused(declineUnknown)
	}
	if in.Amount != c.req.Amount || !strings.EqualFold(in.Currency, c.req.Currency) {
		logf("dojo: amount_mismatch for %s", maskRef(intentID))
		return refused(declineUnknown) // never approve the full amount, never decline money that moved
	}
	ref := in.ID
	if ref == "" {
		ref = intentID
	}
	return outcome{approved: true, ref: truncate(ref, maxRefLen), auth: in.Auth, tip: in.Tip}
}

// run is the sale; a final answer marks its record done (droppable).
func (c *charger) run() outcome {
	o := c.flow()
	if c.reached && o.reason != declineUnknown {
		markDone(c.kv, c.req.Event)
	}
	return o
}

func (c *charger) flow() outcome {
	r := c.req
	if r.Amount <= 0 {
		return refused(declineInvalidAmt)
	}
	if !currencyOK(r.Currency) {
		return refused(declineCurrency)
	}
	if r.Reader == "" {
		return refused(declineNoReader) // no setting to fall back to
	}
	if _, ok := dojoTerminal(r.Reader); !ok {
		return refused(declineInvalidReader) // not a machine id this plugin listed
	}
	if r.Event == "" {
		return refused("terminal_start_failed") // a constant key would replay an old sale
	}

	c.reached = true
	seq, intent, session := 0, "", ""
	if a, ok := findAttempt(c.kv, r.Event); ok {
		// The till re-sends the same event id when the cashier taps Pay again:
		// settle the earlier session before creating another (ut-docs#1762).
		seq, intent, session, c.old = a.Seq, a.Intent, a.Session, a.Old
	}
	if session != "" {
		s, _ := c.session(session)
		if s == nil {
			return refused(declineUnknown) // no answer is never a decline
		}
		switch s.Status {
		case sCaptured:
			return c.settle(intent)
		case sDeclined, sCanceled, sSigReject:
			seq++ // a finished session is never reused; the intent is (Dojo: re-use it)
			if len(c.old) >= maxOld {
				// The list is full: leave this intent (its session ended) and
				// start the next try on a fresh one.
				if c.canCall() {
					_, _ = call(c.b, opIntentCancel, map[string]string{"id": intent})
				}
				intent, c.old = "", nil
			} else {
				c.old = append(c.old, session)
			}
			session = ""
		case sExpired, sAuthorized:
			return c.unconfirmed(intent)
		default:
			return c.follow(intent, session)
		}
	}
	if intent != "" {
		// Re-using the intent of a declined or cancelled try: it must still be
		// open, and for this amount.
		in, _ := c.intent(intent)
		switch {
		case in == nil:
			return refused(declineUnknown)
		case in.Status == iCaptured:
			return c.settle(intent)
		case in.Status == iCanceled:
			// Closed with no money: the next try takes a fresh intent (a new
			// key, or Dojo would hand the cancelled one back).
			intent, c.old = "", nil
			seq++
		case in.Status != iCreated:
			// Authorized, Reversed, Refunded or a new word: money may be held
			// or have moved. A human looks; never a new charge behind them.
			return refused(declineUnknown)
		default:
			// A session-create reply was lost earlier and Dojo may hold that
			// session: follow it, never start a second one.
			id, ok := c.pick(in)
			if !ok {
				return refused(declineUnknown)
			}
			if id != "" {
				return c.adopt(seq, intent, id)
			}
			if in.Amount != r.Amount || !strings.EqualFold(in.Currency, r.Currency) {
				// The basket changed between taps: the open intent is for
				// another amount. Cancel it (no session is on it, so no money
				// can move) and charge the new amount on a fresh intent.
				if c.canCall() {
					_, _ = call(c.b, opIntentCancel, map[string]string{"id": intent})
				}
				intent, c.old = "", nil
				seq++
			}
		}
	}
	if intent == "" {
		o, started := c.createIntent(seq)
		if !started {
			return o
		}
		intent = o.ref
	}
	return c.createSession(seq, intent)
}

// createIntent makes the payment intent. A lost reply is repeated once with the
// SAME key (no money moves until a session exists, so even a second intent
// would be harmless).
func (c *charger) createIntent(seq int) (outcome, bool) {
	r := c.req
	c.old = nil // a new intent has no sessions
	c.save(seq, "", "")
	body := map[string]any{
		"idempotency_key":    idemKey(r.Event, strconv.Itoa(seq)),
		"amount_minor":       r.Amount,
		"currency":           strings.ToUpper(r.Currency),
		"merchant_reference": shortRef("sale", r.Event, strconv.Itoa(seq)),
	}
	var raw []byte
	var ok bool
	for try := 0; try < 2; try++ {
		if !c.canCall() {
			return refused(declineUnknown), false
		}
		raw, ok = call(c.b, opIntentCreate, body)
		if ok && !isLostReply(raw) {
			break
		}
		if try == 1 {
			return refused(declineUnknown), false
		}
	}
	if code := errCode(raw); code != "" {
		return refused(brokerDecline(code)), false
	}
	var created struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &created) != nil || !idRe.MatchString(created.ID) {
		return refused(declineUnknown), false
	}
	c.save(seq, created.ID, "")
	return outcome{ref: created.ID}, true
}

func (c *charger) createSession(seq int, intent string) outcome {
	r := c.req
	body := map[string]any{"terminal_id": r.Reader, "intent_id": intent}
	for try := 0; try < 2; try++ {
		if !c.canCall() {
			return refused(declineUnknown)
		}
		raw, ok := call(c.b, opSessionCreate, body)
		if ok && !isLostReply(raw) {
			if code := errCode(raw); code != "" {
				if try > 0 {
					// A repeat after a lost reply: the refusal may be about
					// our own first session (409 "an active session"), so it
					// proves nothing. Keep the intent; the next tap adopts.
					return refused(declineUnknown)
				}
				// Nothing was created at Dojo: give the unused intent back.
				c.dropIntent(seq, intent)
				return refused(brokerDecline(code))
			}
			var s sessionState
			if json.Unmarshal(raw, &s) != nil || !idRe.MatchString(s.ID) {
				return refused(declineUnknown)
			}
			c.save(seq, intent, s.ID)
			return c.follow(intent, s.ID)
		}
		// The reply was lost: Dojo may hold the session. The intent lists its
		// sessions: adopt it rather than start a second one.
		in, _ := c.intent(intent)
		if in == nil {
			// Cannot tell whether a session is live: never repeat behind the
			// cashier. The record keeps the intent; the next tap reads it again.
			return refused(declineUnknown)
		}
		// Only a session this sale has not already seen end is ours: the
		// history of a reused intent also holds the declined one, in an
		// order Dojo does not document [U].
		id, ok := c.pick(in)
		if !ok {
			return refused(declineUnknown) // two candidates: cannot tell which is live
		}
		if id != "" {
			return c.adopt(seq, intent, id)
		}
		// No session of this try on the intent: the request never arrived. One repeat.
	}
	return refused(declineUnknown)
}

// adopt records a session Dojo holds for this sale and follows it.
func (c *charger) adopt(seq int, intent, session string) outcome {
	c.save(seq, intent, session)
	return c.follow(intent, session)
}

// dropIntent cancels an intent no session was created for and forgets it, so
// the next try of the same sale starts clean. Best effort: a failure only
// leaves an unpaid intent that Dojo expires.
func (c *charger) dropIntent(seq int, intent string) {
	if c.canCall() {
		_, _ = call(c.b, opIntentCancel, map[string]string{"id": intent})
	}
	c.old = nil
	c.save(seq+1, "", "")
}

// unconfirmed: the session ended Expired or Authorized, which Dojo says cannot
// be confirmed from the session. The intent is the authority: Captured means
// paid, anything else is pending for a human, never a decline and never an
// automatic second charge.
func (c *charger) unconfirmed(intent string) outcome {
	if in, _ := c.intent(intent); in != nil && in.Status == iCaptured {
		return c.settle(intent)
	}
	return refused(declineUnknown)
}

// final maps a session status to a final outcome; done=false: not final yet.
func (c *charger) final(intent, status string, afterCancel bool) (outcome, bool) {
	switch status {
	case sCaptured:
		return c.settle(intent), true
	case sDeclined, sSigReject:
		return refused(declineCardDeclined), true
	case sCanceled:
		if afterCancel {
			return refused(declineTimeout), true
		}
		return refused(declineCancelled), true
	case sExpired, sAuthorized:
		return c.unconfirmed(intent), true
	}
	return outcome{}, false
}

func (c *charger) follow(intent, session string) outcome {
	for c.elapsed() < pollBudget {
		if s, code := c.session(session); s != nil {
			if o, done := c.final(intent, s.Status, false); done {
				return o
			}
		} else if code != "" {
			logf("dojo: status poll error %s", code) // transient: keep polling
		}
		c.clk.sleep(pollInterval)
	}
	// Out of time: ask for a cancel (only a request; 422 once the card is in),
	// then read what happened.
	if c.canCall() {
		_, _ = call(c.b, opSessionCancel, map[string]string{"id": session})
	}
	for {
		if !c.canCall() {
			return refused(declineUnknown) // pending: a read could outlive the gate
		}
		if s, _ := c.session(session); s != nil {
			if o, done := c.final(intent, s.Status, true); done {
				return o
			}
		}
		if c.elapsed() >= hardDeadline {
			return refused(declineUnknown) // pending, never declined by guess
		}
		c.clk.sleep(pollInterval)
	}
}

// logOutcome writes the one line a finished authorize leaves in the till log:
// amount, currency and a masked tail of the reference, never a provider id,
// auth code, card detail or message.
func logOutcome(o outcome, amount int64, currency string) {
	if o.approved {
		logf("dojo: APPROVED %d %s (%s)", amount, currency, maskRef(o.ref))
		return
	}
	logf("dojo: DECLINED %d %s (%s)", amount, currency, o.reason)
}
