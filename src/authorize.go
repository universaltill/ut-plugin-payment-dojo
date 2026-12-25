package main

// payment.dojo.authorize: Dojo Pay at Counter through the relay. A sale is two
// objects: a payment intent (what is to be paid, captureMode Auto) and a
// terminal session (the machine takes the card against that intent). The flow
// creates the intent, creates a Sale session on the chosen machine, follows the
// session by polling (Dojo asks for about one read a second) and reads the
// intent back for the final word. It never declines by guess.
//
// The till stops an authorize call at 30 s, or after the wait that the manifest
// declares (authorize_wait_seconds, ut-docs#8740), so: follow the machine, ask
// for a cancel near the end (Dojo accepts it only before the card is presented,
// otherwise 422 and the sale goes on), read what became of it, then answer
// unknown. A later tap of Pay for the same sale settles the same session and
// reports its end; only the tap after that is a new try.
//
// Statuses relied on come from the documented enum (OpenAPI 2026-02-27):
// InitiateRequested, Initiated, Authorized, Captured, CancelRequested,
// Canceled, SignatureVerificationAccepted, SignatureVerificationRejected,
// SignatureVerificationRequired, Expired, Declined. [U] None of them has met a
// real terminal yet.

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	pollInterval = time.Second
	relayCallMax = 15 * time.Second
	cancelEvery  = 5 * time.Second // the cashier's Cancel is asked again this often

	defaultWait = 30  // seconds: a till that sends no authorize_wait_seconds stops the call here
	maxWait     = 300 // the contract: believe no longer wait
	longWait    = 60  // from here on the longer plan below fits

	maxRefLen   = 128
	attemptKeep = 7 * 24 * time.Hour // a finished sale's record

	declineUnknown      = "outcome_unknown"
	declineCancelled    = "cancelled"
	declineTimeout      = "reader_timeout"
	declineNoReader     = "reader_not_bound"
	declineCurrency     = "currency_unsupported"
	declineInvalidAmt   = "invalid_amount"
	declineAuthFailed   = "auth_failed"
	declineBusy         = "reader_busy"
	declineOffline      = "reader_offline"
	declineCardDeclined = "card_declined"
	declineStorage      = "storage_error" // no record could be kept: nothing was sent
	declineNetwork      = "network_error" // Dojo not reached before anything was sent
	declineNoHold       = "hold_not_supported"
)

// plan is how long an authorize may do what, from its start.
type plan struct {
	poll time.Duration // follow the machine until here, then ask for a cancel
	hard time.Duration // read what became of the cancel until here
	gate time.Duration // no relay call may run past this
}

// planFor: the till says how long it waits (authorize_wait_seconds); at least
// 5 s of it stay free. Without the field the till stops the call at 30 s.
func planFor(waitSeconds int) plan {
	w := min(waitSeconds, maxWait)
	if w < longWait {
		return plan{poll: 12 * time.Second, hard: 17 * time.Second, gate: 29 * time.Second}
	}
	d := time.Duration(w) * time.Second
	return plan{poll: d - 45*time.Second, hard: d - 20*time.Second, gate: d - 5*time.Second}
}

// Session statuses (documented enum).
const (
	sInitReq     = "InitiateRequested"
	sInitiated   = "Initiated"
	sCaptured    = "Captured"
	sAuthorized  = "Authorized"
	sDeclined    = "Declined"
	sCancelReq   = "CancelRequested"
	sCanceled    = "Canceled"
	sExpired     = "Expired"
	sSigRequired = "SignatureVerificationRequired"
	sSigAccepted = "SignatureVerificationAccepted"
	sSigReject   = "SignatureVerificationRejected"
)

// Payment intent statuses (documented enum).
const (
	iCreated    = "Created"
	iAuthorized = "Authorized"
	iCaptured   = "Captured"
	iReversed   = "Reversed"
	iRefunded   = "Refunded"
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
	receipt  string // the card slip text, only with the preview on
	held     bool   // a hold was placed, no money taken
	expires  string // when Dojo gives the hold back (RFC 3339)
	// proved: the refusal is about the payment itself: Dojo said how it ended.
	proved bool
	// notCharged: Dojo shows that no try of this sale took money (contract:
	// not_charged). It frees a sale that the till has locked.
	notCharged bool
}

func refused(reason string) outcome { return outcome{reason: reason} }
func ended(reason string) outcome   { return outcome{reason: reason, proved: true} }

// brokerDecline maps a broker refusal of the first try. ONLY a code that proves
// nothing was started may decline; every other code (offline, failed, http_5xx,
// a new one) is outcome_unknown: the request may already be on the machine.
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
	case "binding_mismatch":
		return declineInvalidAmt
	case "not_onboarded", "not_configured", "disabled", "provider_unavailable",
		"invalid_amount", "currency_mismatch", "currency_unsupported",
		"device_role_forbidden", "device_role_unrecorded", "insecure_endpoint",
		"invalid_reader":
		return code
	}
	return declineUnknown
}

// ---- the record of a sale: one file per authorize event ----

type attempt struct {
	Event   string `json:"e"`
	Seq     int    `json:"s"`
	Amount  int64  `json:"a,omitempty"`
	Intent  string `json:"i,omitempty"` // Dojo payment intent id once acknowledged
	Session string `json:"t,omitempty"` // Dojo terminal session id once acknowledged
	// Old: the sessions of this intent that already ended (declined,
	// cancelled) and were left behind; they are never adopted again.
	Old []string `json:"o,omitempty"`
	// Sent: a session may exist for this try. Written before Dojo is asked, so
	// a call that was stopped or whose answer was lost leaves its trace.
	Sent bool `json:"n,omitempty"`
	// Dropped: we asked Dojo to cancel this intent, on which no session was
	// live. Dojo answers 404 for a cancelled intent.
	Dropped bool `json:"x,omitempty"`
	// Late: the wait ran out and we asked for a cancel.
	Late bool  `json:"l,omitempty"`
	Hold bool  `json:"h,omitempty"`
	At   int64 `json:"at"`
	// Done: the till was told how this try ended. The next call of the same
	// event is then a new try; before that it settles this one.
	Done bool `json:"d"`
	// Paid: the end the till was told was "approved".
	Paid bool `json:"p,omitempty"`
}

const maxOld = 4 // finished sessions remembered per intent; then the next try takes a fresh intent

func attemptName(event string) string { return "at-" + nameHash(event) }

func loadAttempt(st blobStore, event string) (a attempt, found bool, err error) {
	found, err = loadFile(st, attemptName(event), &a)
	if found && a.Event != event {
		return attempt{}, false, errors.New("the record belongs to another payment")
	}
	return a, found, err
}

func saveAttempt(st blobStore, clk clock, a attempt) error {
	a.At = clk.now().Unix()
	err := saveFile(st, attemptName(a.Event), a)
	if err != nil {
		logf("dojo: payment record refused: %v", err)
	}
	return err
}

// ---- the flow ----

type request struct {
	Event    string // the till's authorize event id (stable across a re-tap of Pay)
	Reader   string
	Amount   int64
	Currency string
	Wait     int  // authorize_wait_seconds, 0 = not sent
	Hold     bool // place a hold, take no money
}

type charger struct {
	b     brokerAPI
	clk   clock
	st    blobStore
	req   request
	opts  options
	start time.Time
	a     attempt // where the sale stands, as saved

	cancelAt time.Time // when the cashier's Cancel was last sent to Dojo
	tooLate  bool      // Dojo refused the cancel: the card is in
	noted    progressNote
	// owed: an earlier call of this sale may have put a payment on the machine
	// and the till does not know its end. Until Dojo tells it, every refusal is
	// about this call only and must not free the sale.
	owed bool
}

func (c *charger) plan() plan { return planFor(c.req.Wait) }

func (c *charger) save() error { return saveAttempt(c.st, c.clk, c.a) }

// pick finds the session of this sale among the intent's sessions: one not
// already finished. ok=false: more than one candidate, so which one is ours
// cannot be told (the caller answers outcome_unknown).
func (c *charger) pick(in *intentState) (id string, ok bool) {
	for _, s := range in.Sessions {
		if slices.Contains(c.a.Old, s.ID) {
			continue
		}
		if id != "" {
			return "", false
		}
		id = s.ID
	}
	return id, true
}

func (c *charger) elapsed() time.Duration { return c.clk.now().Sub(c.start) }

// canCall: a whole relay call still fits before the till stops this call.
func (c *charger) canCall() bool { return c.elapsed()+relayCallMax <= c.plan().gate }

// isLostReply: the broker could not get Dojo's answer (core's own codes).
func isLostReply(raw []byte) bool {
	switch errCode(raw) {
	case "offline", "failed", "timeout":
		return true
	}
	return strings.HasPrefix(errCode(raw), "http_5")
}

type sessionState struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Receipt string `json:"receipt,omitempty"`
}

type captureState struct {
	Amount int64  `json:"amount"`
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
	RefKnown bool           `json:"refunded_known"` // false: Refunded proves nothing
	Expires  string         `json:"expires_at"`
	Card     cardBlock      `json:"card"`
	Sessions []sessionState `json:"sessions"`
	Captures []captureState `json:"captures"`
}

// get runs a read op and decodes it. nil with code "" = no usable answer.
func (c *charger) get(op, id string, into any) (code string, ok bool) {
	if !c.canCall() {
		return "", false
	}
	return readOp(c.b, op, id, into)
}

func readOp(b brokerAPI, op, id string, into any) (code string, ok bool) {
	raw, got := call(b, op, map[string]string{"id": id})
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
// never a decline: money may have moved (less, or more, than the sale). A hold
// is approved the same way, but on Authorized: then no money was taken.
func (c *charger) settle() outcome {
	want := iCaptured
	if c.a.Hold {
		want = iAuthorized
	}
	in, _ := c.intent(c.a.Intent)
	if in == nil || in.Status != want {
		return refused(declineUnknown)
	}
	if in.Amount != c.req.Amount || !strings.EqualFold(in.Currency, c.req.Currency) {
		logf("dojo: amount_mismatch for %s", maskRef(c.a.Intent))
		return refused(declineUnknown) // never approve the full amount, never decline money that moved
	}
	ref := in.ID
	if ref == "" {
		ref = c.a.Intent
	}
	o := outcome{approved: true, ref: truncate(ref, maxRefLen), auth: in.Card.Auth, tip: in.Tip}
	if c.a.Hold {
		o.held, o.expires, o.tip = true, in.Expires, 0
	} else if c.opts.receipts {
		o.receipt = in.Card.text()
	}
	return o
}

// run is the sale. A final answer closes its record, so the next call of the
// same event is a new try.
func (c *charger) run() outcome {
	if c.req.Event == "" {
		return refused("terminal_start_failed") // a constant key would replay an old sale
	}
	a, found, err := loadAttempt(c.st, c.req.Event)
	if err != nil {
		logf("dojo: nothing sent: %v", err)
		return refused(declineUnknown) // an earlier call of this sale may be paid: we cannot see it
	}
	c.a = a
	c.owed = found && !a.Done && (a.Session != "" || a.Sent)
	o := c.flow(found)
	if !o.approved && c.owed && !o.proved {
		o.reason = declineUnknown
	}
	if !o.approved && o.proved && c.a.Sent {
		o = c.checkDecline(o)
	}
	if o.approved || o.reason != declineUnknown {
		if c.a.Event != "" {
			c.a.Done, c.a.Paid = true, o.approved
			_ = c.save() // not saved: the next tap hears the same end again
		}
		_ = c.st.del(cancelName(c.req.Event)) // it must not cancel the next try
	}
	_ = c.st.del(noteName(c.req.Event)) // over: from now on payment.dojo.status asks Dojo
	return o
}

// nothingTaken: Dojo shows that no try of this sale took money. All tries are
// on one intent (Seq 0; an earlier one would be out of sight), it is still open
// with no capture, and every session on it, ours among them, was declined or
// cancelled. Anything less, or no time to look: false, and the till only hears
// the decline.
// checkDecline reads the intent after a session ended without money: the
// decline stands only while the intent is still open (Created). Anything else,
// or no answer, is unknown.
func (c *charger) checkDecline(o outcome) outcome {
	in, _ := c.intent(c.a.Intent)
	if in == nil || in.Status != iCreated {
		logf("dojo: the session ended without money, the payment does not say so")
		return refused(declineUnknown)
	}
	o.notCharged = c.nothingTaken(in)
	return o
}

func (c *charger) nothingTaken(in *intentState) bool {
	if c.a.Seq != 0 || c.a.Intent == "" || c.a.Session == "" || len(in.Captures) > 0 {
		return false
	}
	ours := false
	for _, s := range in.Sessions {
		if s.Status != sDeclined && s.Status != sCanceled {
			return false
		}
		ours = ours || s.ID == c.a.Session
	}
	return ours
}

func (c *charger) flow(found bool) outcome {
	r := c.req
	if found && c.a.Done && c.a.Paid {
		return c.settle() // the till asks again about a payment it heard "approved" for
	}
	if c.owed {
		// Before anything else, also before this call's own reader and amount
		// are looked at: how did the earlier call end?
		o, nothingThere := c.settleEarlier()
		if !nothingThere {
			return o
		}
	}

	if r.Amount <= 0 {
		return refused(declineInvalidAmt)
	}
	if !currencyOK(r.Currency) {
		return refused(declineCurrency)
	}
	if r.Reader == "" {
		return refused(declineNoReader) // no setting to fall back to
	}
	reader, reason := c.resolveReader(r.Reader)
	if reason != "" {
		return refused(reason)
	}
	if r.Hold && !c.opts.holds {
		return refused(declineNoHold)
	}
	if !found {
		prune(c.st, "at-", c.clk.now(), attemptKeep)
		prune(c.st, "pn-", c.clk.now(), attemptKeep)
		prune(c.st, "cx-", c.clk.now(), attemptKeep)
	}
	c.a.Event, c.a.Amount, c.a.Hold = r.Event, r.Amount, r.Hold

	if c.a.Done { // the till was told the end of the last try: this is a new one
		c.a.Done, c.a.Paid, c.a.Late, c.a.Sent = false, false, false, false
		if c.a.Session != "" {
			c.a.Old = append(c.a.Old, c.a.Session)
			c.a.Session = ""
		}
		if len(c.a.Old) > maxOld {
			// The list is full: leave this intent (its sessions ended) and
			// take a fresh one.
			c.dropIntent()
		}
	}
	if c.a.Intent != "" {
		if o, stop := c.reuseIntent(); stop {
			return o
		}
	}
	if c.a.Intent == "" {
		if o, started := c.createIntent(); !started {
			return o
		}
	}
	return c.createSession(reader)
}

// settleEarlier follows what an earlier call of this sale left at Dojo.
// nothingThere: Dojo shows that it left nothing on a machine.
func (c *charger) settleEarlier() (o outcome, nothingThere bool) {
	if c.a.Session == "" {
		in, _ := c.intent(c.a.Intent)
		if in == nil {
			return refused(declineUnknown), false
		}
		if in.Status != iCreated {
			return c.settle(), false
		}
		id, ok := c.pick(in)
		if !ok {
			return refused(declineUnknown), false
		}
		if id == "" {
			// No session of this try. If a lost request still arrives, Dojo
			// refuses a second active session, and the intent is paid once.
			return outcome{}, true
		}
		c.a.Session = id
		_ = c.save() // found again the same way when it is not kept
	}
	s, _ := c.session(c.a.Session)
	if s == nil {
		return refused(declineUnknown), false // no answer is never a decline
	}
	if o, done := c.final(s.Status); done {
		return o, false
	}
	return c.follow(), false
}

// reuseIntent looks at the intent of an ended try (Dojo: re-use it): it must
// still be open, and for this amount. stop=false: go on, with c.a.Intent, or
// with none when a fresh intent is needed.
func (c *charger) reuseIntent() (o outcome, stop bool) {
	r := c.req
	in, code := c.intent(c.a.Intent)
	switch {
	case in == nil && code == "not_found" && c.a.Dropped:
		// We cancelled it ourselves: Dojo answers 404 for a cancelled intent.
		// Any other 404 proves nothing (another Dojo account, for example).
		c.forgetIntent()
		return o, false
	case in == nil:
		return refused(declineUnknown), true
	case in.Status == iCaptured || in.Status == iAuthorized && c.a.Hold:
		return c.settle(), true
	case in.Status != iCreated:
		// Authorized, Reversed, Refunded or a new word: money may be held or
		// have moved. A human looks; never a new charge behind them.
		return refused(declineUnknown), true
	}
	id, ok := c.pick(in)
	if !ok {
		return refused(declineUnknown), true
	}
	if id != "" {
		// A session we lost sight of: follow it, never start a second one.
		c.a.Session = id
		_ = c.save()
		return c.follow(), true
	}
	if in.Amount != r.Amount || !strings.EqualFold(in.Currency, r.Currency) {
		// The basket changed between taps: the open intent is for another
		// amount. Cancel it (no session is on it, so no money can move).
		c.dropIntent()
		if c.a.Intent != "" {
			// Not confirmed, and a lost session request may still reach it.
			// Never go on with it: the machine would ask for the OLD amount.
			return refused(declineUnknown), true
		}
	}
	return o, false
}

// dropIntent cancels an intent that has no live session. Best effort: a
// failure only leaves an unpaid intent that Dojo voids after 30 days. true:
// Dojo confirmed the cancel, so nothing can be paid on it any more.
func (c *charger) dropIntent() (confirmed bool) {
	c.a.Dropped = true
	if c.canCall() && c.save() == nil {
		raw, ok := call(c.b, opIntentCancel, map[string]string{"id": c.a.Intent})
		confirmed = ok && errCode(raw) == ""
	}
	if c.owed && !confirmed {
		return false // a session we lost may be live on it: keep it in sight
	}
	c.forgetIntent()
	return confirmed
}

// forgetIntent: the next intent needs a new key, or Dojo may hand the old one back.
func (c *charger) forgetIntent() {
	c.a.Seq++
	c.a.Intent, c.a.Session, c.a.Old, c.a.Dropped, c.a.Sent = "", "", nil, false, false
}

// createIntent makes the payment intent. A lost reply is repeated once with the
// SAME key (no money moves until a session exists, so even a second intent
// would be harmless).
func (c *charger) createIntent() (outcome, bool) {
	r := c.req
	if c.save() != nil {
		return refused(declineStorage), false // nothing sent
	}
	seq := strconv.Itoa(c.a.Seq)
	body := map[string]any{
		"idempotency_key":    idemKey(r.Event, seq),
		"amount_minor":       r.Amount,
		"currency":           strings.ToUpper(r.Currency),
		"merchant_reference": shortRef("sale", r.Event, seq),
	}
	op := opIntentCreate
	switch {
	case r.Hold:
		op = opIntentCreateHold
	case c.opts.machineTips:
		op = opIntentCreateTips
	}
	var raw []byte
	var ok bool
	for try := 0; try < 2; try++ {
		if !c.canCall() {
			return refused(declineUnknown), false
		}
		raw, ok = call(c.b, op, body)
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
	c.a.Intent = created.ID
	return outcome{}, true
}

func (c *charger) createSession(reader string) outcome {
	if cancelAsked(c.st, c.req.Event) {
		// Cancel was pressed. If a session request of this try may have been
		// sent, it may be live on the machine: the history of the intent does
		// not have to list it. Then nothing is cancelled and nothing proven.
		if c.owed {
			return refused(declineUnknown)
		}
		c.dropIntent()
		return ended(declineCancelled)
	}
	c.a.Sent = true
	if c.save() != nil {
		return refused(declineStorage) // not sent: the next tap could not find the payment
	}
	c.note(sInitReq, "")
	body := map[string]any{"terminal_id": reader, "intent_id": c.a.Intent}
	for try := 0; try < 2; try++ {
		if !c.canCall() {
			return refused(declineUnknown)
		}
		raw, ok := call(c.b, opSessionCreate, body)
		if ok && !isLostReply(raw) {
			if code := errCode(raw); code != "" {
				if try > 0 || c.owed {
					// A repeat after a lost reply: the refusal may be about
					// our own first session (409 "an active session"), so it
					// proves nothing. Keep the intent; the next tap adopts.
					return refused(declineUnknown)
				}
				why := brokerDecline(code)
				if why != declineUnknown {
					// Nothing was created at Dojo: give the unused intent back.
					c.dropIntent()
					_ = c.save()
				}
				return refused(why)
			}
			var s sessionState
			if json.Unmarshal(raw, &s) != nil || !idRe.MatchString(s.ID) {
				return refused(declineUnknown)
			}
			c.a.Session = s.ID
			_ = c.save() // not kept: the intent lists it
			return c.follow()
		}
		// The reply was lost: Dojo may hold the session. The intent lists its
		// sessions: adopt it rather than start a second one.
		in, _ := c.intent(c.a.Intent)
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
			c.a.Session = id
			_ = c.save()
			return c.follow()
		}
		// No session of this try on the intent: the request never arrived. One repeat.
	}
	return refused(declineUnknown)
}

// settleCaptured: the session says Captured. Dojo does not say that the intent
// shows it at the same instant [U], so a few reads are allowed.
func (c *charger) settleCaptured() outcome {
	for range 3 {
		if o := c.settle(); o.approved || !c.canCall() {
			return o
		}
		c.clk.sleep(pollInterval)
	}
	return refused(declineUnknown)
}

// final maps a session status to a final outcome; done=false: not final yet.
func (c *charger) final(status string) (o outcome, done bool) {
	switch status {
	case sCaptured:
		return c.settleCaptured(), true
	case sAuthorized:
		// The end of a hold. On a sale the capture may still follow: go on
		// reading until the intent says that the money was taken.
		o = c.settle()
		return o, o.approved || c.a.Hold
	case sExpired:
		// Dojo: the result cannot be confirmed from the session. The intent is
		// the authority; what it does not confirm is pending for a human, never
		// a decline and never an automatic second charge.
		return c.settle(), true
	case sDeclined:
		return ended(declineCardDeclined), true
	case sSigReject:
		// The cashier's "no" must have reached Dojo before the money moved.
		if in, _ := c.intent(c.a.Intent); in == nil || in.Status == iCaptured {
			return refused(declineUnknown), true
		}
		return ended(declineCardDeclined), true
	case sCanceled:
		if c.a.Late && !cancelAsked(c.st, c.req.Event) {
			return ended(declineTimeout), true
		}
		return ended(declineCancelled), true
	}
	return outcome{}, false
}

// askCancel asks Dojo to stop the session. It is only a request; Dojo refuses
// it (422) once the card is in, and then the payment goes on.
func (c *charger) askCancel() {
	if !c.canCall() {
		return
	}
	c.cancelAt = c.clk.now()
	raw, ok := call(c.b, opSessionCancel, map[string]string{"id": c.a.Session})
	if ok && errCode(raw) == "cancel_too_late" {
		c.tooLate = true
	}
}

func (c *charger) follow() outcome {
	pl := c.plan()
	if c.a.Late {
		c.askCancel() // the cashier was told that this payment did not come
	}
	for c.elapsed() < pl.poll {
		if s, code := c.session(c.a.Session); s != nil {
			if o, done := c.final(s.Status); done {
				return c.withSlip(o, s)
			}
			c.note(s.Status, c.a.Session)
		} else if code != "" {
			logf("dojo: status poll error %s", code) // transient: keep polling
		}
		if !c.tooLate && cancelAsked(c.st, c.req.Event) && c.clk.now().Sub(c.cancelAt) >= cancelEvery {
			c.askCancel()
		}
		c.clk.sleep(pollInterval)
	}
	// Out of time: ask for a cancel, then read what happened.
	if !c.a.Late {
		c.a.Late = true
		_ = c.save()
	}
	c.askCancel()
	for {
		if !c.canCall() {
			return refused(declineUnknown) // pending: a read could outlive the gate
		}
		if s, _ := c.session(c.a.Session); s != nil {
			if o, done := c.final(s.Status); done {
				return c.withSlip(o, s)
			}
			c.note(s.Status, c.a.Session)
		}
		if c.elapsed() >= pl.hard {
			return refused(declineUnknown) // pending, never declined by guess
		}
		c.clk.sleep(pollInterval)
	}
}

// withSlip prefers the slip text Dojo sent with the session.
func (c *charger) withSlip(o outcome, s *sessionState) outcome {
	if o.approved && !o.held && c.opts.receipts && s.Receipt != "" {
		o.receipt = s.Receipt
	}
	return o
}

// note keeps the running authorize's note fresh: at once when it changes,
// otherwise every noteEvery.
func (c *charger) note(status, session string) {
	n := progressNote{Word: progressWord(status)}
	if status == sSigRequired {
		n.Ask = session
	}
	now := c.clk.now()
	if n.Word == c.noted.Word && n.Ask == c.noted.Ask && now.Unix()-c.noted.At < int64(noteEvery/time.Second) {
		return
	}
	writeNote(c.st, c.clk, c.req.Event, n)
	n.At = now.Unix()
	c.noted = n
}

// logOutcome writes the one line a finished authorize leaves in the till log:
// amount, currency and a masked tail of the reference, never a provider id,
// auth code, card detail or message.
func logOutcome(o outcome, amount int64, currency string) {
	switch {
	case o.held:
		logf("dojo: HELD %d %s (%s)", amount, currency, maskRef(o.ref))
	case o.approved:
		logf("dojo: APPROVED %d %s (%s)", amount, currency, maskRef(o.ref))
	default:
		logf("dojo: DECLINED %d %s (%s)", amount, currency, o.reason)
	}
}
