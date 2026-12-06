package http_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/payments/paymentstest"
	"github.com/abuzaforfagun/stripe-marchant-sandbox/internal/refunds"
)

type refundResponse struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
}

func refund(t *testing.T, e *env, oid, key, body string) (int, refundResponse, string) {
	t.Helper()
	resp, b := postPath(t, e.srv, "/orders/"+oid+"/refund", key, body)
	var rr refundResponse
	if resp.StatusCode == http.StatusAccepted {
		if err := json.Unmarshal(b, &rr); err != nil {
			t.Fatalf("decode %s: %v", b, err)
		}
	}
	return resp.StatusCode, rr, string(b)
}

// refundRaw is refund without t, for goroutines.
func refundRaw(e *env, oid, body string) (int, error) {
	req, _ := http.NewRequest("POST", e.srv.URL+"/orders/"+oid+"/refund", strings.NewReader(body))
	req.Header.Set("Idempotency-Key", uuid.NewString())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

func countJournals(t *testing.T, e *env, oid, kind string) int {
	t.Helper()
	var n int
	if err := e.pool.QueryRow(`SELECT count(*) FROM ledger_journals WHERE order_id = $1 AND kind = $2`, oid, kind).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func activeRefunded(t *testing.T, e *env, oid string) int64 {
	t.Helper()
	var n int64
	if err := e.pool.QueryRow(`SELECT coalesce(sum(amount), 0) FROM refunds
		WHERE order_id = $1 AND status IN ('pending','requires_action','succeeded')`, oid).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// race runs every call at once behind a start signal and returns their results.
func race[T any](calls []func() (T, error)) ([]T, error) {
	var wg sync.WaitGroup
	start := make(chan struct{})
	out := make([]T, len(calls))
	errs := make([]error, len(calls))
	for i, c := range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			out[i], errs[i] = c()
		}()
	}
	close(start)
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// Done when: two refunds sent at the same time that together exceed the payment: one is
// rejected. Then many concurrent amounts never refund more than the payment.
func TestRefundConcurrentRequestsNeverOverRefund(t *testing.T) {
	e := newEnvPrice(t, 10000)
	oid, _ := paidOrder(t, e)

	codes, err := race([]func() (int, error){
		func() (int, error) { return refundRaw(e, oid, `{"amount":6000}`) },
		func() (int, error) { return refundRaw(e, oid, `{"amount":6000}`) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !(codes[0] == 202 && codes[1] == 409 || codes[0] == 409 && codes[1] == 202) {
		t.Fatalf("want one 202 and one 409, got %v", codes)
	}

	var calls []func() (int, error)
	for i := range 20 {
		amount := 150 + 100*(i%7)
		calls = append(calls, func() (int, error) { return refundRaw(e, oid, fmt.Sprintf(`{"amount":%d}`, amount)) })
	}
	codes, err = race(calls)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range codes {
		if c != 202 && c != 409 {
			t.Fatalf("want only 202 or 409, got %v", codes)
		}
	}
	if got := activeRefunded(t, e, oid); got > 10000 {
		t.Fatalf("refunded %d of a 10000 payment", got)
	}
	o := getOrderDetail(t, e, oid)
	if o.RefundedAmount != activeRefunded(t, e, oid) || o.Status == "paid" {
		t.Fatalf("order %s refunded_amount %d, active %d", o.Status, o.RefundedAmount, activeRefunded(t, e, oid))
	}
	checkQueries(t, e, oid)
}

func TestRefundPartialThenFull(t *testing.T) {
	e := newEnvPrice(t, 10000)
	oid, pi := paidOrder(t, e)

	code, r1, b := refund(t, e, oid, uuid.NewString(), `{"amount":3000}`)
	if code != 202 || r1.Status != "succeeded" || r1.Amount != 3000 || r1.Currency != "USD" {
		t.Fatalf("first refund: %d %s", code, b)
	}
	if o := getOrderDetail(t, e, oid); o.Status != "partially_refunded" || o.RefundedAmount != 3000 || o.PaymentStatus != "paid" {
		t.Fatalf("after 30: %+v", o)
	}
	// No amount: everything that is left.
	code, r2, b := refund(t, e, oid, uuid.NewString(), `{"reason":"duplicate"}`)
	if code != 202 || r2.Amount != 7000 {
		t.Fatalf("second refund: %d %s", code, b)
	}
	o := getOrderDetail(t, e, oid)
	if o.Status != "refunded" || o.RefundedAmount != 10000 || len(o.Refunds) != 2 {
		t.Fatalf("after 70: %+v", o)
	}
	if n := countJournals(t, e, oid, "refund_succeeded"); n != 2 {
		t.Fatalf("want 2 refund_succeeded journals, got %d", n)
	}
	code, _, b = refund(t, e, oid, uuid.NewString(), `{"amount":1}`)
	if code != 409 {
		t.Fatalf("third refund: want 409, got %d %s", code, b)
	}
	if len(e.gw.Refunds(pi)) != 2 {
		t.Fatalf("want 2 refunds at Stripe, got %d", len(e.gw.Refunds(pi)))
	}
	checkQueries(t, e, oid)
}

func TestRefundIdempotencyKey(t *testing.T) {
	e := newEnvPrice(t, 10000)
	oid, pi := paidOrder(t, e)
	key := uuid.NewString()

	code1, r1, b1 := refund(t, e, oid, key, `{"amount":2500}`)
	code2, r2, b2 := refund(t, e, oid, key, `{"amount":2500}`)
	if code1 != 202 || code2 != 202 || r1 != r2 || b1 != b2 {
		t.Fatalf("replay differs: %d %s / %d %s", code1, b1, code2, b2)
	}
	if r1.ID != refunds.NewID(oid, key) {
		t.Fatalf("refund id %s is not derived from the key", r1.ID)
	}
	if code, _, _ := refund(t, e, oid, key, `{"amount":2600}`); code != 422 {
		t.Fatalf("same key, other body: want 422, got %d", code)
	}
	var rows int
	e.pool.QueryRow(`SELECT count(*) FROM refunds WHERE order_id = $1`, oid).Scan(&rows)
	if rows != 1 || len(e.gw.Refunds(pi)) != 1 {
		t.Fatalf("want 1 row and 1 Stripe refund, got %d and %d", rows, len(e.gw.Refunds(pi)))
	}
	for _, k := range e.gw.RefundKeys() {
		if k != "refund:"+r1.ID {
			t.Fatalf("unexpected Stripe idempotency key %s", k)
		}
	}
}

func TestRefundRejectedByStripeFreesAmount(t *testing.T) {
	e := newEnvPrice(t, 10000)
	oid, _ := paidOrder(t, e)

	e.gw.SetRefundCreate(paymentstest.RefundCreate{RejectCode: "charge_already_refunded"})
	code, _, b := refund(t, e, oid, uuid.NewString(), `{"amount":10000}`)
	if code != 409 || !strings.Contains(b, "charge_already_refunded") {
		t.Fatalf("want 409 naming the code, got %d %s", code, b)
	}
	o := getOrderDetail(t, e, oid)
	if len(o.Refunds) != 1 || o.Refunds[0].Status != "failed" || o.Refunds[0].FailureReason == nil ||
		*o.Refunds[0].FailureReason != "charge_already_refunded" || o.Status != "paid" {
		t.Fatalf("after rejection: %+v", o)
	}

	e.gw.SetRefundCreate(paymentstest.RefundCreate{})
	if code, r, b := refund(t, e, oid, uuid.NewString(), `{"amount":10000}`); code != 202 || r.Status != "succeeded" {
		t.Fatalf("amount should be free again: %d %s", code, b)
	}
	checkQueries(t, e, oid)
}

func backdate(t *testing.T, e *env, refundID string, age time.Duration) {
	t.Helper()
	if _, err := e.pool.Exec(`UPDATE refunds SET created_at = now() - make_interval(secs => $2) WHERE id = $1`,
		refundID, age.Seconds()); err != nil {
		t.Fatal(err)
	}
}

func stripeIDOf(t *testing.T, e *env, refundID string) (string, string) {
	t.Helper()
	var sid *string
	var status string
	if err := e.pool.QueryRow(`SELECT stripe_refund_id, status FROM refunds WHERE id = $1`, refundID).Scan(&sid, &status); err != nil {
		t.Fatal(err)
	}
	if sid == nil {
		return "", status
	}
	return *sid, status
}

// Done when: if Stripe's answer to a refund is lost, the sweeper finishes the refund without
// refunding twice, even after Stripe has forgotten the idempotency key.
func TestRefundSweeperFinishesLostAnswers(t *testing.T) {
	for _, tc := range []struct {
		name        string
		age         time.Duration
		expireKeys  bool
		createdAtSt bool // the lost create did reach Stripe
	}{
		{"answer lost", 3 * time.Minute, false, true},
		{"answer lost, key expired", 25 * time.Hour, true, true},
		{"request never arrived", 3 * time.Minute, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnvPrice(t, 10000)
			oid, pi := paidOrder(t, e)
			if tc.createdAtSt {
				e.gw.SetRefundCreate(paymentstest.RefundCreate{LoseResponse: true})
			} else {
				e.gw.SetRefundCreate(paymentstest.RefundCreate{Unknown: true})
			}
			code, r, b := refund(t, e, oid, uuid.NewString(), `{"amount":4000}`)
			if code != 202 || r.Status != "pending" {
				t.Fatalf("want 202 pending, got %d %s", code, b)
			}
			e.gw.SetRefundCreate(paymentstest.RefundCreate{})
			if sid, _ := stripeIDOf(t, e, r.ID); sid != "" {
				t.Fatalf("stripe id saved despite the lost answer: %s", sid)
			}
			// Holds its amount meanwhile.
			if code, _, _ := refund(t, e, oid, uuid.NewString(), `{"amount":6001}`); code != 409 {
				t.Fatalf("pending refund should hold its amount, got %d", code)
			}

			// Too young: the sweeper leaves it alone.
			if _, err := e.refunds.RetryStuck(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, st := stripeIDOf(t, e, r.ID); st != "pending" {
				t.Fatalf("young refund was touched: %s", st)
			}

			backdate(t, e, r.ID, tc.age)
			if tc.expireKeys {
				e.gw.ExpireRefundKeys()
			}
			if _, err := e.refunds.RetryStuck(t.Context()); err != nil {
				t.Fatal(err)
			}
			sid, st := stripeIDOf(t, e, r.ID)
			if st != "succeeded" || sid == "" {
				t.Fatalf("sweeper did not finish the refund: %q %s", sid, st)
			}
			if n := len(e.gw.Refunds(pi)); n != 1 {
				t.Fatalf("want exactly 1 refund at Stripe, got %d", n)
			}
			if o := getOrderDetail(t, e, oid); o.Status != "partially_refunded" || o.RefundedAmount != 4000 {
				t.Fatalf("order after sweep: %+v", o)
			}
			checkQueries(t, e, oid)
		})
	}
}

func TestRefundErrors(t *testing.T) {
	e := newEnvPrice(t, 10000)
	paid, _ := paidOrder(t, e)
	unpaid := e.createOrder(t)
	for _, tc := range []struct {
		name, oid, key, body string
		want                 int
	}{
		{"missing key", paid, "", `{}`, 400},
		{"bad order id", "nope", uuid.NewString(), `{}`, 400},
		{"zero amount", paid, uuid.NewString(), `{"amount":0}`, 400},
		{"fractional amount", paid, uuid.NewString(), `{"amount":10.5}`, 400},
		{"client currency", paid, uuid.NewString(), `{"amount":10,"currency":"EUR"}`, 400},
		{"bad reason", paid, uuid.NewString(), `{"reason":"changed_mind"}`, 400},
		{"unknown order", uuid.NewString(), uuid.NewString(), `{}`, 404},
		{"unpaid order", unpaid, uuid.NewString(), `{}`, 409},
		{"too much", paid, uuid.NewString(), `{"amount":10001}`, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, b := postPath(t, e.srv, "/orders/"+tc.oid+"/refund", tc.key, tc.body)
			if resp.StatusCode != tc.want {
				t.Fatalf("want %d, got %d %s", tc.want, resp.StatusCode, b)
			}
			if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
				t.Fatalf("want a problem body, got %s", ct)
			}
		})
	}
	_, _, b := refund(t, e, paid, uuid.NewString(), `{"amount":10001}`)
	if !strings.Contains(b, "10000 USD") {
		t.Fatalf("409 should say what is left: %s", b)
	}
}

// ---------------------------------------------------------------- refund webhooks

func refundObject(id string) string {
	// Stale, misleading payload values: Sync must fetch the refund from Stripe instead.
	return fmt.Sprintf(`{"id":%q,"object":"refund","status":"canceled","amount":1}`, id)
}

func TestRefundWebhookReplaysChangeStateOnce(t *testing.T) {
	e := newEnvPrice(t, 10000)
	oid, _ := paidOrder(t, e)
	e.gw.SetRefundCreate(paymentstest.RefundCreate{Status: "pending"})
	code, r, b := refund(t, e, oid, uuid.NewString(), `{"amount":10000}`)
	if code != 202 || r.Status != "pending" {
		t.Fatalf("refund: %d %s", code, b)
	}
	sid, _ := stripeIDOf(t, e, r.ID)
	var before int
	e.pool.QueryRow(`SELECT version FROM orders WHERE id = $1`, oid).Scan(&before)

	e.gw.SetRefundStatus(sid, "succeeded", "")
	var calls []func() (int, error)
	for range 10 {
		body := objectEvent(newEventID(t, e), "refund.updated", refundObject(sid))
		calls = append(calls, func() (int, error) {
			code, _, err := deliverRaw(e, body, signature(body, testWebhookSecret, time.Now()))
			return code, err
		})
	}
	codes, err := race(calls)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range codes {
		if c != 200 {
			t.Fatalf("want all 200, got %v", codes)
		}
	}
	var after int
	e.pool.QueryRow(`SELECT version FROM orders WHERE id = $1`, oid).Scan(&after)
	if _, st := stripeIDOf(t, e, r.ID); st != "succeeded" || after != before+1 || countJournals(t, e, oid, "refund_succeeded") != 1 {
		t.Fatalf("want one change: status %s, version %d -> %d, journals %d", st, before, after, countJournals(t, e, oid, "refund_succeeded"))
	}
	if o := getOrderDetail(t, e, oid); o.Status != "refunded" {
		t.Fatalf("order %s", o.Status)
	}
	checkQueries(t, e, oid)
}

func TestRefundWebhookSucceededThenFailedReverses(t *testing.T) {
	e := newEnvPrice(t, 10000)
	oid, _ := paidOrder(t, e)
	code, r, b := refund(t, e, oid, uuid.NewString(), `{}`)
	if code != 202 || r.Status != "succeeded" {
		t.Fatalf("refund: %d %s", code, b)
	}
	if o := getOrderDetail(t, e, oid); o.Status != "refunded" {
		t.Fatalf("order %s", o.Status)
	}
	sid, _ := stripeIDOf(t, e, r.ID)
	e.gw.SetRefundStatus(sid, "failed", "expired_or_canceled_card")
	sendObject(t, e, "refund.failed", refundObject(sid))
	sendObject(t, e, "refund.updated", refundObject(sid)) // a replay changes nothing

	o := getOrderDetail(t, e, oid)
	if o.Status != "paid" || o.RefundedAmount != 0 || o.Refunds[0].Status != "failed" ||
		o.Refunds[0].FailureReason == nil || *o.Refunds[0].FailureReason != "expired_or_canceled_card" {
		t.Fatalf("after failure: %+v", o)
	}
	if countJournals(t, e, oid, "refund_reversed") != 1 || countJournals(t, e, oid, "refund_succeeded") != 1 {
		t.Fatal("want one refund_succeeded and one refund_reversed journal")
	}
	// The money is back, so it can be refunded again.
	if code, _, b := refund(t, e, oid, uuid.NewString(), `{"amount":10000}`); code != 202 {
		t.Fatalf("refund again: %d %s", code, b)
	}
	checkQueries(t, e, oid)
}

func TestRefundWebhookDashboardRefundsAndOrder(t *testing.T) {
	e := newEnvPrice(t, 10000)
	oid, pi := paidOrder(t, e)

	// Made in the Dashboard; only charge.refunded reaches us.
	dash := e.gw.AddRefund(pi, 2500, "succeeded")
	sendObject(t, e, "charge.refunded", fmt.Sprintf(`{"id":"ch_123","object":"charge","payment_intent":%q,"receipt_email":"a@b.c"}`, pi))
	o := getOrderDetail(t, e, oid)
	if len(o.Refunds) != 1 || o.Refunds[0].Source != "dashboard" || o.Status != "partially_refunded" || o.RefundedAmount != 2500 {
		t.Fatalf("dashboard refund: %+v", o)
	}

	// Out of order: refund.failed arrives before refund.created, for a refund that already failed.
	late := e.gw.AddRefund(pi, 1000, "failed")
	sendObject(t, e, "refund.failed", refundObject(late.ID))
	sendObject(t, e, "refund.created", refundObject(late.ID))
	sendObject(t, e, "refund.updated", refundObject(dash.ID))
	o = getOrderDetail(t, e, oid)
	if len(o.Refunds) != 2 || o.Refunds[1].Status != "failed" || o.RefundedAmount != 2500 || o.Status != "partially_refunded" {
		t.Fatalf("after late events: %+v", o)
	}
	if n := countJournals(t, e, oid, "refund_succeeded"); n != 1 {
		t.Fatalf("want 1 refund journal, got %d", n)
	}
	var stored string
	evt := sendObject(t, e, "charge.refunded", fmt.Sprintf(`{"id":"ch_123","object":"charge","payment_intent":%q,"receipt_email":"a@b.c"}`, pi))
	e.pool.QueryRow(`SELECT payload::text FROM stripe_events WHERE id = $1`, evt).Scan(&stored)
	if strings.Contains(stored, "a@b.c") {
		t.Fatal("receipt_email was stored")
	}
	checkQueries(t, e, oid)
}

func TestRefundWebhookUnknownPaymentIsIgnored(t *testing.T) {
	e := newEnv(t)
	evt := sendObject(t, e, "charge.refunded", `{"id":"ch_1","object":"charge","payment_intent":"pi_notours"}`)
	if st, _ := eventStatus(t, e, evt); st != "ignored" {
		t.Fatalf("want ignored, got %s", st)
	}
}

// Lock order: a refund request, refund events and repeated payment successes for one order, all
// at once, finish without a deadlock (lock_timeout would turn one into a 500).
func TestRefundLockOrderNoDeadlock(t *testing.T) {
	e := newEnvPrice(t, 10000)
	oid, pi := paidOrder(t, e)
	e.gw.SetRefundCreate(paymentstest.RefundCreate{Status: "pending"})
	_, first, _ := refund(t, e, oid, uuid.NewString(), `{"amount":1000}`)
	sid, _ := stripeIDOf(t, e, first.ID)
	e.gw.SetRefundStatus(sid, "succeeded", "")
	e.gw.SetRefundCreate(paymentstest.RefundCreate{})

	var calls []func() (int, error)
	for i := range 4 {
		calls = append(calls, func() (int, error) { return refundRaw(e, oid, fmt.Sprintf(`{"amount":%d}`, 1000+i)) })
		for _, ev := range []struct{ typ, obj string }{
			{"refund.updated", refundObject(sid)},
			{"payment_intent.succeeded", ""},
		} {
			var body []byte
			if ev.obj == "" {
				body = eventBody("evt_"+strings.ReplaceAll(uuid.NewString(), "-", ""), ev.typ, pi)
			} else {
				body = objectEvent("evt_"+strings.ReplaceAll(uuid.NewString(), "-", ""), ev.typ, ev.obj)
			}
			calls = append(calls, func() (int, error) {
				code, _, err := deliverRaw(e, body, signature(body, testWebhookSecret, time.Now()))
				return code, err
			})
		}
	}
	t.Cleanup(func() {
		e.pool.Exec(`DELETE FROM stripe_events WHERE payload->'data'->'object'->>'id' IN ($1, $2)`, sid, pi)
	})
	codes, err := race(calls)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range codes {
		if c != 200 && c != 202 && c != 409 {
			t.Fatalf("want 200/202/409 only, got %v", codes)
		}
	}
	if _, st := stripeIDOf(t, e, first.ID); st != "succeeded" {
		t.Fatalf("first refund %s", st)
	}
	checkQueries(t, e, oid)
}

// A retry of a request whose Stripe answer was lost, after Stripe forgot the idempotency key and
// our own idempotency record expired: it must find the refund at Stripe, not create a second.
func TestRefundRetryAfterKeysExpireDoesNotRefundTwice(t *testing.T) {
	e := newEnvPrice(t, 10000)
	oid, pi := paidOrder(t, e)
	key := uuid.NewString()
	e.gw.SetRefundCreate(paymentstest.RefundCreate{LoseResponse: true})
	code, r, b := refund(t, e, oid, key, `{"amount":3000}`)
	if code != 202 || r.Status != "pending" {
		t.Fatalf("want 202 pending, got %d %s", code, b)
	}
	// 24 hours later: both idempotency records are gone.
	e.gw.ExpireRefundKeys()
	if _, err := e.pool.Exec(`DELETE FROM idempotency_keys WHERE scope = $1`, "POST /orders/"+oid+"/refund"); err != nil {
		t.Fatal(err)
	}
	code, r2, b := refund(t, e, oid, key, `{"amount":3000}`)
	if code != 202 || r2.ID != r.ID || r2.Status != "succeeded" {
		t.Fatalf("retry: %d %s", code, b)
	}
	if n := len(e.gw.Refunds(pi)); n != 1 {
		t.Fatalf("want 1 refund at Stripe, got %d", n)
	}
	checkQueries(t, e, oid)
}

// Money taken for an order that is not paid (06 flags it) has no revenue booked, so a Dashboard
// refund of it is flagged for a person, not booked.
func TestRefundOfUnbookedPaymentIsFlagged(t *testing.T) {
	e := newEnvPrice(t, 10000)
	oid, pi := payingOrder(t, e)
	if _, err := e.pool.Exec(`UPDATE orders SET status = 'cancelled' WHERE id = $1`, oid); err != nil {
		t.Fatal(err)
	}
	e.gw.SetStatus(pi, "succeeded", "")
	send(t, e, newEventID(t, e), "payment_intent.succeeded", pi) // flagged by 06

	dash := e.gw.AddRefund(pi, 10000, "succeeded")
	evt := sendObject(t, e, "refund.created", refundObject(dash.ID))
	if st, detail := eventStatus(t, e, evt); st != "flagged" || !detail.Valid {
		t.Fatalf("want flagged, got %s", st)
	}
	var rows, journals int
	e.pool.QueryRow(`SELECT (SELECT count(*) FROM refunds WHERE order_id = $1), (SELECT count(*) FROM ledger_journals WHERE order_id = $1)`, oid).Scan(&rows, &journals)
	if rows != 0 || journals != 0 {
		t.Fatalf("want nothing recorded, got %d refunds and %d journals", rows, journals)
	}
}
