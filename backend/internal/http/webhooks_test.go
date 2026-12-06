package http_test

import (
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stripe/stripe-go/v87/webhook"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/ledger"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/orders"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments"
)

// newEventID returns a fresh Stripe-style event id and removes its stripe_events row afterwards.
func newEventID(t *testing.T, e *env) string {
	t.Helper()
	id := "evt_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	t.Cleanup(func() { e.pool.Exec(`DELETE FROM stripe_events WHERE id = $1`, id) })
	return id
}

// eventBody is a minimal Stripe event for a PaymentIntent. The object carries a client secret
// and a stale status, as real payloads can, to prove neither is stored nor trusted.
func eventBody(evtID, typ, piID string) []byte {
	return fmt.Appendf(nil, `{"id":%q,"object":"event","api_version":"2020-08-27","created":%d,"livemode":false,"type":%q,
		"data":{"object":{"id":%q,"object":"payment_intent","status":"requires_payment_method","amount":1,"currency":"usd",
		"client_secret":"%s_secret_leak"}}}`, evtID, time.Now().Unix(), typ, piID, piID)
}

func signature(body []byte, secret string, at time.Time) string {
	return fmt.Sprintf("t=%d,v1=%s", at.Unix(), hex.EncodeToString(webhook.ComputeSignature(at, body, secret)))
}

func deliver(t *testing.T, e *env, body []byte, sig string) (int, string) {
	t.Helper()
	code, b, err := deliverRaw(e, body, sig)
	if err != nil {
		t.Fatal(err)
	}
	return code, b
}

// deliverRaw is deliver without t, for use in goroutines.
func deliverRaw(e *env, body []byte, sig string) (int, string, error) {
	req, _ := http.NewRequest("POST", e.srv.URL+"/webhooks/stripe", strings.NewReader(string(body)))
	if sig != "" {
		req.Header.Set("Stripe-Signature", sig)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), nil
}

// send signs and delivers a PaymentIntent event and requires a 200.
func send(t *testing.T, e *env, evtID, typ, piID string) {
	t.Helper()
	body := eventBody(evtID, typ, piID)
	if code, b := deliver(t, e, body, signature(body, testWebhookSecret, time.Now())); code != http.StatusOK {
		t.Fatalf("deliver %s %s: %d %s", typ, evtID, code, b)
	}
}

// payingOrder creates an order, starts its payment and returns the order and PaymentIntent ids.
func payingOrder(t *testing.T, e *env) (string, string) {
	t.Helper()
	oid := e.createOrder(t)
	if r, _, b := pay(t, e, oid, uuid.NewString()); r.StatusCode != http.StatusOK {
		t.Fatalf("pay: %d %s", r.StatusCode, b)
	}
	return oid, livePI(t, e, oid)
}

func livePI(t *testing.T, e *env, oid string) string {
	t.Helper()
	var pi string
	if err := e.pool.QueryRow(`SELECT stripe_payment_intent_id FROM payments WHERE order_id = $1 ORDER BY attempt DESC LIMIT 1`, oid).Scan(&pi); err != nil {
		t.Fatal(err)
	}
	return pi
}

type state struct {
	payment, order, eventStatus string
	lastError                   sql.NullString
	version                     int
	paid                        bool
}

func stateOf(t *testing.T, e *env, oid, piID, evtID string) state {
	t.Helper()
	var s state
	if err := e.pool.QueryRow(`SELECT p.status, p.last_error, o.status, o.version, o.paid_at IS NOT NULL
		FROM payments p JOIN orders o ON o.id = p.order_id WHERE p.stripe_payment_intent_id = $1 AND o.id = $2`, piID, oid).
		Scan(&s.payment, &s.lastError, &s.order, &s.version, &s.paid); err != nil {
		t.Fatal(err)
	}
	if evtID != "" {
		if err := e.pool.QueryRow(`SELECT status FROM stripe_events WHERE id = $1`, evtID).Scan(&s.eventStatus); err != nil {
			t.Fatalf("event %s: %v", evtID, err)
		}
	}
	return s
}

func countEvents(t *testing.T, e *env, evtID string) int {
	t.Helper()
	var n int
	if err := e.pool.QueryRow(`SELECT count(*) FROM stripe_events WHERE id = $1`, evtID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestWebhookRejectsBadSignature(t *testing.T) {
	e := newEnv(t)
	_, pi := payingOrder(t, e)
	evt := newEventID(t, e)
	body := eventBody(evt, "payment_intent.succeeded", pi)
	tampered := []byte(strings.Replace(string(body), "payment_intent.succeeded", "payment_intent.canceled", 1))

	for name, tc := range map[string]struct {
		body []byte
		sig  string
	}{
		"no header":      {body, ""},
		"wrong secret":   {body, signature(body, "whsec_other", time.Now())},
		"tampered body":  {tampered, signature(body, testWebhookSecret, time.Now())},
		"stale":          {body, signature(body, testWebhookSecret, time.Now().Add(-10*time.Minute))},
		"garbage header": {body, "t=abc,v1=zz"},
	} {
		t.Run(name, func(t *testing.T) {
			code, b := deliver(t, e, tc.body, tc.sig)
			if code != http.StatusBadRequest || !strings.Contains(b, "Stripe-Signature") {
				t.Fatalf("want 400, got %d %s", code, b)
			}
		})
	}
	if countEvents(t, e, evt) != 0 {
		t.Fatal("an unverified event must not be stored")
	}
}

func TestWebhookSucceededPaysOrderOnceUnderReplays(t *testing.T) {
	e := newEnv(t)
	oid, pi := payingOrder(t, e)
	before := stateOf(t, e, oid, pi, "")
	e.gw.SetStatus(pi, "succeeded", "")
	evt := newEventID(t, e)
	body := eventBody(evt, "payment_intent.succeeded", pi)
	sig := signature(body, testWebhookSecret, time.Now())

	// The same event 10 times at once, then 5 more times one after another.
	var wg sync.WaitGroup
	startGun := make(chan struct{})
	errs := make(chan error, 10)
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startGun
			code, b, err := deliverRaw(e, body, sig)
			if err == nil && code != http.StatusOK {
				err = fmt.Errorf("status %d: %s", code, b)
			}
			errs <- err
		}()
	}
	close(startGun)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	for range 5 {
		if code, b := deliver(t, e, body, sig); code != http.StatusOK {
			t.Fatalf("replay: %d %s", code, b)
		}
	}
	// A different event about the same success (e.g. a resend under a new id) is a no-op too.
	send(t, e, newEventID(t, e), "payment_intent.succeeded", pi)

	s := stateOf(t, e, oid, pi, evt)
	if s.payment != "succeeded" || s.order != "paid" || !s.paid || s.eventStatus != "processed" {
		t.Fatalf("want succeeded/paid/processed, got %+v", s)
	}
	if s.version != before.version+1 {
		t.Fatalf("order must change exactly once: version %d -> %d", before.version, s.version)
	}
	if countEvents(t, e, evt) != 1 {
		t.Fatal("want one stored event")
	}
	var leaked bool
	if err := e.pool.QueryRow(`SELECT payload::text LIKE '%secret%' FROM stripe_events WHERE id = $1`, evt).Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if leaked {
		t.Fatal("client secret must not be stored in stripe_events")
	}
}

func TestWebhookOutOfOrderEndsInRightState(t *testing.T) {
	e := newEnv(t)
	oid, pi := payingOrder(t, e)

	// 3DS: requires_action, then processing.
	e.gw.SetStatus(pi, "requires_action", "")
	send(t, e, newEventID(t, e), "payment_intent.requires_action", pi)
	if s := stateOf(t, e, oid, pi, ""); s.payment != "requires_action" || s.order != "awaiting_payment" {
		t.Fatalf("after requires_action: %+v", s)
	}

	// Stripe has moved on to succeeded, but the success event arrives first and the older
	// processing and requires_action events arrive late.
	e.gw.SetStatus(pi, "succeeded", "")
	send(t, e, newEventID(t, e), "payment_intent.succeeded", pi)
	paid := stateOf(t, e, oid, pi, "")
	lateProcessing := newEventID(t, e)
	send(t, e, lateProcessing, "payment_intent.processing", pi)
	send(t, e, newEventID(t, e), "payment_intent.requires_action", pi)
	send(t, e, newEventID(t, e), "payment_intent.payment_failed", pi)

	s := stateOf(t, e, oid, pi, lateProcessing)
	if s.payment != "succeeded" || s.order != "paid" || s.version != paid.version || s.eventStatus != "processed" {
		t.Fatalf("late events must not undo success: %+v (paid version %d)", s, paid.version)
	}
}

func TestWebhookPaymentFailedKeepsPaymentLive(t *testing.T) {
	e := newEnv(t)
	oid, pi := payingOrder(t, e)

	e.gw.SetStatus(pi, "processing", "")
	send(t, e, newEventID(t, e), "payment_intent.processing", pi)
	e.gw.SetStatus(pi, "requires_payment_method", "Your card was declined.")
	send(t, e, newEventID(t, e), "payment_intent.payment_failed", pi)

	s := stateOf(t, e, oid, pi, "")
	if s.payment != "requires_payment_method" || s.lastError.String != "Your card was declined." || s.order != "awaiting_payment" || s.paid {
		t.Fatalf("want a live declined payment on an unpaid order, got %+v", s)
	}
	// The declined PaymentIntent is still the one to pay: /pay reuses it.
	if r, _, b := pay(t, e, oid, uuid.NewString()); r.StatusCode != http.StatusOK {
		t.Fatalf("pay after decline: %d %s", r.StatusCode, b)
	}
	if e.gw.Created() != 1 || livePI(t, e, oid) != pi {
		t.Fatalf("a declined PaymentIntent must be reused, got %d created", e.gw.Created())
	}

	// A second decline with a new message updates last_error only.
	e.gw.SetStatus(pi, "requires_payment_method", "Your card has insufficient funds.")
	send(t, e, newEventID(t, e), "payment_intent.payment_failed", pi)
	if s := stateOf(t, e, oid, pi, ""); s.lastError.String != "Your card has insufficient funds." {
		t.Fatalf("last_error not updated: %+v", s)
	}
}

func TestWebhookCanceledAllowsNewAttempt(t *testing.T) {
	e := newEnv(t)
	oid, pi := payingOrder(t, e)

	e.gw.SetStatus(pi, "canceled", "")
	send(t, e, newEventID(t, e), "payment_intent.canceled", pi)
	if s := stateOf(t, e, oid, pi, ""); s.payment != "canceled" || s.order != "awaiting_payment" {
		t.Fatalf("after cancel: %+v", s)
	}

	if r, _, b := pay(t, e, oid, uuid.NewString()); r.StatusCode != http.StatusOK {
		t.Fatalf("pay after cancel: %d %s", r.StatusCode, b)
	}
	if next := livePI(t, e, oid); next == pi || e.gw.Created() != 2 {
		t.Fatalf("want a second PaymentIntent after cancel, got %s (%d created)", next, e.gw.Created())
	}
	// A late success event for the canceled one cannot happen at Stripe; a replayed cancel is a no-op.
	send(t, e, newEventID(t, e), "payment_intent.canceled", pi)
	if s := stateOf(t, e, oid, pi, ""); s.payment != "canceled" {
		t.Fatalf("replayed cancel: %+v", s)
	}
}

func TestWebhookAmountMismatchIsFlagged(t *testing.T) {
	e := newEnv(t)
	oid, pi := payingOrder(t, e)
	// Our record disagrees with Stripe's amount.
	if _, err := e.pool.Exec(`UPDATE payments SET amount = amount + 1 WHERE stripe_payment_intent_id = $1`, pi); err != nil {
		t.Fatal(err)
	}
	e.gw.SetStatus(pi, "succeeded", "")
	evt := newEventID(t, e)
	send(t, e, evt, "payment_intent.succeeded", pi)

	s := stateOf(t, e, oid, pi, evt)
	if s.eventStatus != "flagged" || s.payment != "requires_payment_method" || s.order != "awaiting_payment" || s.paid {
		t.Fatalf("a mismatched amount must be flagged and change nothing, got %+v", s)
	}
	var detail string
	e.pool.QueryRow(`SELECT error FROM stripe_events WHERE id = $1`, evt).Scan(&detail)
	if !strings.Contains(detail, pi) {
		t.Fatalf("flag detail should name the PaymentIntent, got %q", detail)
	}

	// An event id is processed once, ever: resending it, even after the data is fixed, is a
	// duplicate. Reprocessing needs the row deleted first.
	if _, err := e.pool.Exec(`UPDATE payments SET amount = amount - 1 WHERE stripe_payment_intent_id = $1`, pi); err != nil {
		t.Fatal(err)
	}
	send(t, e, evt, "payment_intent.succeeded", pi)
	if s := stateOf(t, e, oid, pi, evt); s.eventStatus != "flagged" || s.order != "awaiting_payment" {
		t.Fatalf("resent event must be a duplicate, got %+v", s)
	}
	if _, err := e.pool.Exec(`DELETE FROM stripe_events WHERE id = $1`, evt); err != nil {
		t.Fatal(err)
	}
	send(t, e, evt, "payment_intent.succeeded", pi)
	if s := stateOf(t, e, oid, pi, evt); s.eventStatus != "processed" || s.order != "paid" {
		t.Fatalf("after deleting the row, the resent event must be processed, got %+v", s)
	}
}

func TestWebhookUnknownEventsAreStoredAndIgnored(t *testing.T) {
	e := newEnv(t)
	for name, tc := range map[string]struct{ typ, obj string }{
		"unhandled type":           {"customer.created", "cus_123"},
		"refund before feature 08": {"charge.refunded", "ch_123"},
		"not our PaymentIntent":    {"payment_intent.succeeded", "pi_notours123"},
	} {
		t.Run(name, func(t *testing.T) {
			evt := newEventID(t, e)
			send(t, e, evt, tc.typ, tc.obj)
			var status string
			var processed bool
			if err := e.pool.QueryRow(`SELECT status, processed_at IS NOT NULL FROM stripe_events WHERE id = $1`, evt).Scan(&status, &processed); err != nil {
				t.Fatal(err)
			}
			if status != "ignored" || !processed {
				t.Fatalf("want ignored and processed_at set, got %s %v", status, processed)
			}
		})
	}
}

func TestWebhookStripeErrorRollsBackForRetry(t *testing.T) {
	e := newEnv(t)
	oid, pi := payingOrder(t, e)
	e.gw.SetStatus(pi, "succeeded", "")
	e.gw.SetFailGet(fmt.Errorf("%w: timeout", payments.ErrGateway))
	evt := newEventID(t, e)
	body := eventBody(evt, "payment_intent.succeeded", pi)

	if code, b := deliver(t, e, body, signature(body, testWebhookSecret, time.Now())); code != http.StatusInternalServerError {
		t.Fatalf("want 500 so Stripe retries, got %d %s", code, b)
	}
	if countEvents(t, e, evt) != 0 {
		t.Fatal("a failed event must leave no row, or the retry would be dropped as a duplicate")
	}
	if s := stateOf(t, e, oid, pi, ""); s.order != "awaiting_payment" {
		t.Fatalf("nothing may change on failure: %+v", s)
	}

	// Stripe's retry (same event, new signature) succeeds.
	e.gw.SetFailGet(nil)
	if code, b := deliver(t, e, body, signature(body, testWebhookSecret, time.Now())); code != http.StatusOK {
		t.Fatalf("retry: %d %s", code, b)
	}
	if s := stateOf(t, e, oid, pi, evt); s.order != "paid" || s.eventStatus != "processed" {
		t.Fatalf("after retry: %+v", s)
	}
}

func TestWebhookRejectsOversizedBody(t *testing.T) {
	e := newEnv(t)
	body := []byte(`{"pad":"` + strings.Repeat("x", 600<<10) + `"}`)
	code, _ := deliver(t, e, body, signature(body, testWebhookSecret, time.Now()))
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("want 413, got %d", code)
	}
}

func TestWebhookDoesNotStorePersonalData(t *testing.T) {
	e := newEnv(t)
	evt := newEventID(t, e)
	body := fmt.Appendf(nil, `{"id":%q,"object":"event","created":%d,"livemode":false,"type":"charge.succeeded",
		"data":{"object":{"id":"ch_123","object":"charge","amount":100,
		"billing_details":{"email":"someone@example.com","name":"Some One"},
		"payment_method_details":{"card":{"last4":"4242","fingerprint":"fp123"}}}}}`, evt, time.Now().Unix())
	if code, b := deliver(t, e, body, signature(body, testWebhookSecret, time.Now())); code != http.StatusOK {
		t.Fatalf("%d %s", code, b)
	}
	var stored string
	if err := e.pool.QueryRow(`SELECT payload::text FROM stripe_events WHERE id = $1`, evt).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"someone@example.com", "4242", "fp123"} {
		if strings.Contains(stored, leak) {
			t.Fatalf("payload must not keep %q: %s", leak, stored)
		}
	}
	if !strings.Contains(stored, `"amount": 100`) {
		t.Fatalf("the rest of the payload should be kept: %s", stored)
	}
}

// Different events for one order and /pay calls, all at once: the order lock serializes them,
// nothing deadlocks, and the order is paid exactly once.
func TestWebhookConcurrentEventsAndPay(t *testing.T) {
	e := newEnv(t)
	oid, pi := payingOrder(t, e)
	before := stateOf(t, e, oid, pi, "")
	e.gw.SetStatus(pi, "succeeded", "")

	type call func() error
	var calls []call
	for _, typ := range []string{"payment_intent.processing", "payment_intent.succeeded", "payment_intent.requires_action", "payment_intent.succeeded"} {
		body := eventBody(newEventID(t, e), typ, pi)
		calls = append(calls, func() error {
			code, b, err := deliverRaw(e, body, signature(body, testWebhookSecret, time.Now()))
			if err == nil && code != http.StatusOK {
				err = fmt.Errorf("%s: %d %s", typ, code, b)
			}
			return err
		})
	}
	for range 4 {
		calls = append(calls, func() error {
			req, _ := http.NewRequest("POST", e.srv.URL+"/orders/"+oid+"/pay", nil)
			req.Header.Set("Idempotency-Key", uuid.NewString())
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return err
			}
			resp.Body.Close()
			// 200 while unpaid, 409 once paid: both fine. Anything else is not.
			if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusConflict {
				return fmt.Errorf("pay: %d", resp.StatusCode)
			}
			return nil
		})
	}

	var wg sync.WaitGroup
	startGun := make(chan struct{})
	errs := make(chan error, len(calls))
	for _, c := range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startGun
			errs <- c()
		}()
	}
	close(startGun)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	s := stateOf(t, e, oid, pi, "")
	if s.payment != "succeeded" || s.order != "paid" || s.version != before.version+1 || e.gw.Created() != 1 {
		t.Fatalf("want one PaymentIntent and the order paid once, got %+v (version before %d, created %d)", s, before.version, e.gw.Created())
	}
}

// booked counts what feature 07 writes for an order.
type booked struct{ journals, entries, outbox, fulfilments int }

func bookedFor(t *testing.T, e *env, oid string) booked {
	t.Helper()
	var b booked
	if err := e.pool.QueryRow(`SELECT
		(SELECT count(*) FROM ledger_journals WHERE order_id = $1),
		(SELECT count(*) FROM ledger_entries le JOIN ledger_journals lj ON lj.id = le.journal_id WHERE lj.order_id = $1),
		(SELECT count(*) FROM outbox WHERE order_id = $1),
		(SELECT count(*) FROM fulfilments WHERE order_id = $1)`, oid).
		Scan(&b.journals, &b.entries, &b.outbox, &b.fulfilments); err != nil {
		t.Fatal(err)
	}
	return b
}

// drainOutbox runs the worker on the order's messages until none are left.
func drainOutbox(t *testing.T, e *env, oid string) {
	t.Helper()
	for range 10 {
		handled, err := e.worker.ProcessNextFor(t.Context(), oid)
		if err != nil {
			t.Fatal(err)
		}
		if !handled {
			return
		}
	}
	t.Fatal("outbox did not drain")
}

func getOrder(t *testing.T, e *env, oid string) orders.Order {
	t.Helper()
	resp, err := http.Get(e.srv.URL + "/orders/" + oid)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var o orders.Order
	if err := json.NewDecoder(resp.Body).Decode(&o); err != nil {
		t.Fatal(err)
	}
	return o
}

// Feature 07's "Done when": many deliveries of the same success at once, plus different events
// for the same PaymentIntent, give 1 balanced journal, 1 outbox row and 1 fulfilment.
func TestWebhookSucceededBooksAndFulfilsOnce(t *testing.T) {
	e := newEnv(t)
	oid, pi := payingOrder(t, e)
	e.gw.SetStatus(pi, "succeeded", "")
	evt := newEventID(t, e)
	same := eventBody(evt, "payment_intent.succeeded", pi)
	bodies := [][]byte{}
	for range 10 {
		bodies = append(bodies, same)
	}
	bodies = append(bodies,
		eventBody(newEventID(t, e), "payment_intent.succeeded", pi),
		eventBody(newEventID(t, e), "payment_intent.succeeded", pi))

	var wg sync.WaitGroup
	startGun := make(chan struct{})
	errs := make(chan error, len(bodies))
	for _, body := range bodies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startGun
			code, b, err := deliverRaw(e, body, signature(body, testWebhookSecret, time.Now()))
			if err == nil && code != http.StatusOK {
				err = fmt.Errorf("status %d: %s", code, b)
			}
			errs <- err
		}()
	}
	close(startGun)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	if b := bookedFor(t, e, oid); b != (booked{journals: 1, entries: 2, outbox: 1}) {
		t.Fatalf("after the deliveries: %+v", b)
	}
	var debit, credit int64
	if err := e.pool.QueryRow(`SELECT
		coalesce(sum(le.amount) FILTER (WHERE le.direction = 'debit' AND le.account = 'stripe_receivable'), 0),
		coalesce(sum(le.amount) FILTER (WHERE le.direction = 'credit' AND le.account = 'revenue'), 0)
		FROM ledger_entries le JOIN ledger_journals lj ON lj.id = le.journal_id WHERE lj.order_id = $1`, oid).Scan(&debit, &credit); err != nil {
		t.Fatal(err)
	}
	if debit != e.price || credit != e.price {
		t.Fatalf("want DR stripe_receivable / CR revenue for %d, got %d / %d", e.price, debit, credit)
	}
	im, err := ledger.NewRepo(e.pool).Imbalances(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(im.UnbalancedJournals) != 0 {
		t.Fatalf("unbalanced journals: %v", im.UnbalancedJournals)
	}
	if o := getOrder(t, e, oid); o.Status != "paid" || o.FulfilledAt != nil {
		t.Fatalf("before the worker runs: %+v", o)
	}

	drainOutbox(t, e, oid)
	drainOutbox(t, e, oid)
	if b := bookedFor(t, e, oid); b != (booked{journals: 1, entries: 2, outbox: 1, fulfilments: 1}) {
		t.Fatalf("after the worker: %+v", b)
	}
	if o := getOrder(t, e, oid); o.FulfilledAt == nil {
		t.Fatal("fulfilled_at should be set once the worker has run")
	}

	// A later resend changes nothing.
	send(t, e, evt, "payment_intent.succeeded", pi)
	if b := bookedFor(t, e, oid); b != (booked{journals: 1, entries: 2, outbox: 1, fulfilments: 1}) {
		t.Fatalf("after a resend: %+v", b)
	}
}

// A failure anywhere in the paying transaction leaves nothing half-done.
func TestWebhookFailureInPayingTxLeavesNothing(t *testing.T) {
	e := newEnv(t)
	oid, pi := payingOrder(t, e)
	e.gw.SetStatus(pi, "succeeded", "")
	// A clashing outbox row makes the enqueue, the last write of the paying tx, fail.
	if _, err := e.pool.Exec(`INSERT INTO outbox (topic, order_id) VALUES ('order.paid', $1)`, oid); err != nil {
		t.Fatal(err)
	}
	evt := newEventID(t, e)
	body := eventBody(evt, "payment_intent.succeeded", pi)
	if code, b := deliver(t, e, body, signature(body, testWebhookSecret, time.Now())); code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d %s", code, b)
	}
	if s := stateOf(t, e, oid, pi, ""); s.order != "awaiting_payment" || s.payment != "requires_payment_method" {
		t.Fatalf("nothing may change: %+v", s)
	}
	if b := bookedFor(t, e, oid); b.journals != 0 || b.entries != 0 || countEvents(t, e, evt) != 0 {
		t.Fatalf("no ledger or event row may remain: %+v, events %d", b, countEvents(t, e, evt))
	}

	// Once the clash is gone, Stripe's retry pays and books the order.
	if _, err := e.pool.Exec(`DELETE FROM outbox WHERE order_id = $1`, oid); err != nil {
		t.Fatal(err)
	}
	if code, b := deliver(t, e, body, signature(body, testWebhookSecret, time.Now())); code != http.StatusOK {
		t.Fatalf("retry: %d %s", code, b)
	}
	if b := bookedFor(t, e, oid); b != (booked{journals: 1, entries: 2, outbox: 1}) {
		t.Fatalf("after retry: %+v", b)
	}
}

// Only the path that pays the order books it: declines, processing, cancels, flagged events and
// orders that were already paid write no ledger and no outbox row.
func TestWebhookNoBookingWithoutPayingTheOrder(t *testing.T) {
	e := newEnv(t)

	oid, pi := payingOrder(t, e)
	for _, step := range []struct{ status, typ string }{
		{"processing", "payment_intent.processing"},
		{"requires_payment_method", "payment_intent.payment_failed"},
		{"requires_action", "payment_intent.requires_action"},
		{"canceled", "payment_intent.canceled"},
	} {
		e.gw.SetStatus(pi, step.status, "")
		send(t, e, newEventID(t, e), step.typ, pi)
	}
	if b := bookedFor(t, e, oid); b != (booked{}) {
		t.Fatalf("non-success events booked something: %+v", b)
	}

	// Flagged: our amount disagrees with Stripe's.
	flaggedOrder, flaggedPI := payingOrder(t, e)
	if _, err := e.pool.Exec(`UPDATE payments SET amount = amount + 1 WHERE stripe_payment_intent_id = $1`, flaggedPI); err != nil {
		t.Fatal(err)
	}
	e.gw.SetStatus(flaggedPI, "succeeded", "")
	evt := newEventID(t, e)
	send(t, e, evt, "payment_intent.succeeded", flaggedPI)
	if s := stateOf(t, e, flaggedOrder, flaggedPI, evt); s.eventStatus != "flagged" {
		t.Fatalf("want flagged, got %+v", s)
	}
	if b := bookedFor(t, e, flaggedOrder); b != (booked{}) {
		t.Fatalf("a flagged event booked something: %+v", b)
	}

	// Already paid: only the payment row catches up.
	paidOrder, paidPI := payingOrder(t, e)
	if _, err := e.pool.Exec(`UPDATE orders SET status = 'paid', paid_at = now() WHERE id = $1`, paidOrder); err != nil {
		t.Fatal(err)
	}
	e.gw.SetStatus(paidPI, "succeeded", "")
	send(t, e, newEventID(t, e), "payment_intent.succeeded", paidPI)
	if s := stateOf(t, e, paidOrder, paidPI, ""); s.payment != "succeeded" {
		t.Fatalf("payment should catch up: %+v", s)
	}
	if b := bookedFor(t, e, paidOrder); b != (booked{}) {
		t.Fatalf("an already-paid order was booked again: %+v", b)
	}
}
