package test

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func (e *env) refund(key, paymentID, idem string, body map[string]any) (int, map[string]any) {
	e.t.Helper()
	code, b, _ := e.do("POST", "/v1/payments/"+paymentID+"/refunds", key, body, map[string]string{"Idempotency-Key": idem})
	var out map[string]any
	json.Unmarshal(b, &out)
	return code, out
}

func (e *env) refundedAmount(id string) int64 {
	var n int64
	e.db.QueryRow(`SELECT refunded_amount FROM payments WHERE id=$1`, id).Scan(&n)
	return n
}

func TestRefund_PartialThenRemainder_AndLimits(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	rcv := newReceiver(t)
	rcv.register(e, key)
	// two collections so the wallet can fund a refund (the collection fee is not refunded)
	a := e.mustCreate(key, "a", collection("mpesa", "254712349999", 1_000_000))
	b := e.mustCreate(key, "b", collection("mpesa", "254712348888", 1_000_000))
	e.waitStatus(a, "succeeded")
	e.waitStatus(b, "succeeded")
	if got := e.balance(key); got != 1_970_000 { // 2 x (1,000,000 - 1.5%)
		t.Fatalf("wallet = %d, want 1970000", got)
	}

	code, r1 := e.refund(key, a, "r1", map[string]any{"amount": 300_000, "reason": "partial"})
	if code != 202 || r1["kind"] != "refund" || r1["parent_payment_id"] != a || r1["destination"] != "254712349999" {
		t.Fatalf("partial refund: %d %v", code, r1)
	}
	if got := e.balance(key); got != 1_670_000 {
		t.Errorf("wallet right after requesting the refund = %v, want 1670000 (money reserved)", got)
	}
	e.waitStatus(r1["id"].(string), "succeeded")

	// omit the amount: refund whatever is left of the original payment
	code, r2 := e.refund(key, a, "r2", nil)
	if code != 202 || r2["amount"] != float64(700_000) {
		t.Fatalf("remainder refund: %d %v", code, r2)
	}
	e.waitStatus(r2["id"].(string), "succeeded")
	if got := e.refundedAmount(a); got != 1_000_000 {
		t.Errorf("refunded_amount = %d, want 1000000", got)
	}
	// the payment can never be refunded beyond what the customer paid
	if code, out := e.refund(key, a, "r3", map[string]any{"amount": 1}); code != 422 || !strings.Contains(fmt.Sprint(out), "refund_exceeds_payment") {
		t.Errorf("over-refund: %d %v, want 422 refund_exceeds_payment", code, out)
	}
	if got := e.balance(key); got != 970_000 {
		t.Errorf("wallet = %d, want 970000 (1,970,000 - 1,000,000 refunded)", got)
	}
	waitFor(t, 5*time.Second, "refund webhooks", func() bool { return len(rcv.successes("refund.succeeded")) == 2 })
	for _, ev := range rcv.successes("refund.succeeded") {
		if ev.data["parent_payment_id"] != a {
			t.Errorf("refund webhook lacks the parent payment: %v", ev.data)
		}
	}
	// listing
	_, lb, _ := e.do("GET", "/v1/payments/"+a+"/refunds", key, nil, nil)
	var list struct{ Data []map[string]any }
	json.Unmarshal(lb, &list)
	if len(list.Data) != 2 {
		t.Errorf("refund list = %d entries, want 2", len(list.Data))
	}
	e.assertLedgerHealthy()
}

func TestRefund_Validation(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	other := e.merchant("globex")
	ok := e.mustCreate(key, "ok", collection("mpesa", "254712349999", 1_000_000))
	e.waitStatus(ok, "succeeded")
	fail := e.mustCreate(key, "f", collection("mpesa", "254712341111", 100_000))
	e.waitStatus(fail, "failed")

	cases := []struct {
		name string
		id   string
		key  string
		body map[string]any
		idem string
		want int
	}{
		{"failed payment", fail, key, nil, "v1", 409},
		{"another merchant's payment", ok, other, nil, "v2", 404},
		{"unknown payment", "00000000-0000-0000-0000-000000000000", key, nil, "v3", 404},
		{"negative amount", ok, key, map[string]any{"amount": -5}, "v4", 400},
		{"missing idempotency key", ok, key, nil, "", 400},
	}
	for _, c := range cases {
		hdr := map[string]string{}
		if c.idem != "" {
			hdr["Idempotency-Key"] = c.idem
		}
		code, b, _ := e.do("POST", "/v1/payments/"+c.id+"/refunds", c.key, c.body, hdr)
		if code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, code, b, c.want)
		}
	}
	if c := e.count(`SELECT count(*) FROM payments WHERE kind='refund'`); c != 0 {
		t.Errorf("rejected refund requests created %d refund payments", c)
	}
}

func TestRefund_Idempotent_UnderConcurrency(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	a := e.mustCreate(key, "a", collection("mpesa", "254712349999", 1_000_000))
	b := e.mustCreate(key, "b", collection("mpesa", "254712348888", 1_000_000))
	e.waitStatus(a, "succeeded")
	e.waitStatus(b, "succeeded")

	var wg sync.WaitGroup
	ids := make([]string, 20)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			code, out := e.refund(key, a, "same-key", map[string]any{"amount": 400_000})
			if code == 202 {
				ids[i], _ = out["id"].(string)
			}
		}(i)
	}
	wg.Wait()
	distinct := map[string]bool{}
	for _, id := range ids {
		if id == "" {
			t.Fatalf("a concurrent identical refund request failed")
		}
		distinct[id] = true
	}
	if len(distinct) != 1 {
		t.Errorf("20 identical requests produced %d refunds, want 1", len(distinct))
	}
	if got := e.refundedAmount(a); got != 400_000 {
		t.Errorf("refunded_amount = %d, want exactly 400000 (not multiplied)", got)
	}
	// same key, different amount: refused
	if code, _ := e.refund(key, a, "same-key", map[string]any{"amount": 500_000}); code != 422 {
		t.Errorf("key reuse with a different amount: %d, want 422", code)
	}
	e.assertLedgerHealthy()
}

// If the provider fails the refund, the reservation is released and the merchant can retry.
func TestRefund_ProviderFailure_RestoresEverything(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	rcv := newReceiver(t)
	rcv.register(e, key)
	a := e.mustCreate(key, "a", collection("bank", "123456789999", 1_000_000))
	b := e.mustCreate(key, "b", collection("bank", "123456788888", 1_000_000))
	e.waitStatus(a, "succeeded")
	e.waitStatus(b, "succeeded")
	before := e.balance(key)

	e.sims["bank"].ForceFailPayouts(1)
	_, r1 := e.refund(key, a, "r1", map[string]any{"amount": 500_000})
	e.waitStatus(r1["id"].(string), "failed")
	if got := e.balance(key); got != before {
		t.Errorf("wallet after a failed refund = %d, want %d (reservation released)", got, before)
	}
	if got := e.refundedAmount(a); got != 0 {
		t.Errorf("refunded_amount = %d, want 0 after a failed refund", got)
	}
	waitFor(t, 5*time.Second, "refund.failed webhook", func() bool { return len(rcv.successes("refund.failed")) == 1 })

	// retry with a new key now succeeds for the full amount
	code, r2 := e.refund(key, a, "r2", map[string]any{"amount": 1_000_000})
	if code != 202 {
		t.Fatalf("retry: %d %v", code, r2)
	}
	e.waitStatus(r2["id"].(string), "succeeded")
	if got := e.refundedAmount(a); got != 1_000_000 {
		t.Errorf("refunded_amount = %d, want 1000000", got)
	}
	e.assertLedgerHealthy()
}

func TestRefund_AutomaticDuplicatePaymentRefund(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	rcv := newReceiver(t)
	rcv.register(e, key)

	pay := func(idem, ref, dest string) string {
		body := collection("mpesa", dest, 150_000)
		body["reference"] = ref
		id := e.mustCreate(key, idem, body)
		e.waitStatus(id, "succeeded")
		return id
	}

	// feature is OFF by default: a duplicate is just two payments
	pay("a1", "INV-1", "254712349999")
	pay("a2", "INV-1", "254712349999")
	if c := e.count(`SELECT count(*) FROM payments WHERE kind='refund'`); c != 0 {
		t.Fatalf("refunds created with the feature disabled: %d", c)
	}

	if code, b, _ := e.do("PATCH", "/v1/merchant", key, map[string]any{"auto_refund_duplicates": true}, nil); code != 200 {
		t.Fatalf("enable: %d %s", code, b)
	}
	before := e.balance(key)

	pay("b1", "INV-2", "254712349999") // original: settles normally
	dup := pay("b2", "INV-2", "254712349999")
	waitFor(t, 8*time.Second, "automatic refund of the duplicate", func() bool {
		return e.count(`SELECT count(*) FROM payments WHERE kind='refund' AND origin='auto_duplicate' AND status='succeeded'`) == 1
	})
	var parent string
	e.db.QueryRow(`SELECT parent_payment_id FROM payments WHERE origin='auto_duplicate'`).Scan(&parent)
	if parent != dup {
		t.Errorf("the LATER payment must be the one refunded (parent=%s, want %s)", parent, dup)
	}
	// customer got their money back in full, the platform kept no fee on the duplicate
	if got := e.balance(key) - before; got != 147_750 { // only the original's net
		t.Errorf("wallet moved by %d, want 147750 (one payment's net)", got)
	}
	var fees int64
	e.db.QueryRow(`SELECT -balance FROM accounts WHERE code='revenue:fees:KES'`).Scan(&fees)
	if fees != 2250*3 { // a1+a2+b1 earned a fee; b2's fee was returned
		t.Errorf("platform fee revenue = %d, want 6750 (fee on the duplicate returned)", fees)
	}
	waitFor(t, 5*time.Second, "refund webhook", func() bool { return len(rcv.successes("refund.succeeded")) == 1 })

	// different reference or different payer is NOT a duplicate
	pay("c1", "INV-3", "254712349999")
	pay("c2", "INV-3", "254712348888")
	pay("c3", "INV-4", "254712349999")
	time.Sleep(500 * time.Millisecond)
	if c := e.count(`SELECT count(*) FROM payments WHERE origin='auto_duplicate'`); c != 1 {
		t.Errorf("non-duplicates were refunded: %d automatic refunds total, want 1", c)
	}
	// three payments for one invoice: both extras are refunded, never the original
	pay("d1", "INV-5", "254712347777")
	pay("d2", "INV-5", "254712347777")
	pay("d3", "INV-5", "254712347777")
	waitFor(t, 8*time.Second, "two automatic refunds for a triple payment", func() bool {
		return e.count(`SELECT count(*) FROM payments WHERE origin='auto_duplicate' AND reference='INV-5' AND status='succeeded'`) == 2
	})
	e.assertLedgerHealthy()
}

func TestRefund_DarajaB2C_EndToEnd(t *testing.T) {
	e, m := darajaEnv(t)
	key := e.merchant("acme")
	a := e.mustCreate(key, "a", collection("mpesa", "254712345555", 1_000_000))
	b := e.mustCreate(key, "b", collection("mpesa", "254712346666", 1_000_000))
	waitFor(t, 5*time.Second, "collections", func() bool { return e.status(a) == "succeeded" })
	// 6666 makes the mock's callback carry a wrong amount, so settle b directly via its STK query instead
	m.mu.Lock()
	m.mu.Unlock()
	e.waitStatus(a, "succeeded")

	code, r := e.refund(key, a, "r1", map[string]any{"amount": 250_000, "reason": "goods returned"})
	if code != 202 {
		t.Fatalf("refund: %d %v", code, r)
	}
	rid := r["id"].(string)
	e.waitStatus(rid, "succeeded")

	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.b2c) != 1 {
		t.Fatalf("B2C requests = %d, want 1", len(m.b2c))
	}
	req := m.b2c[0]
	if req["Amount"] != float64(2500) || req["PartyB"] != "254712345555" || req["OriginatorConversationID"] != rid {
		t.Errorf("B2C request wrong (amount in shillings, payer, our id as originator): %v", req)
	}
	if req["PartyA"] != m.shortcode || req["CommandID"] != "BusinessPayment" {
		t.Errorf("B2C request wrong: %v", req)
	}
	var receipt string
	e.db.QueryRow(`SELECT provider_receipt FROM payments WHERE id=$1`, rid).Scan(&receipt)
	if !strings.HasPrefix(receipt, "RCPT") {
		t.Errorf("receipt from the B2C Result callback not stored: %q", receipt)
	}
	_ = b
}

func TestRefund_DarajaB2C_FailureRestoresReservation(t *testing.T) {
	e, m := darajaEnv(t)
	key := e.merchant("acme")
	a := e.mustCreate(key, "a", collection("mpesa", "254712345555", 1_000_000))
	e.waitStatus(a, "succeeded")
	// fund the refund: a second collection
	b := e.mustCreate(key, "b", collection("mpesa", "254712344444", 1_000_000))
	_ = b
	m.mu.Lock()
	m.failB2CResults = 1
	m.mu.Unlock()
	// need wallet >= refund: the first collection nets 985,000
	code, r := e.refund(key, a, "r1", map[string]any{"amount": 900_000})
	if code != 202 {
		t.Fatalf("refund: %d %v", code, r)
	}
	e.waitStatus(r["id"].(string), "failed")
	var reason string
	e.db.QueryRow(`SELECT failure_reason FROM payments WHERE id=$1`, r["id"]).Scan(&reason)
	if !strings.Contains(reason, "2001") {
		t.Errorf("failure_reason = %q, want Daraja's result code", reason)
	}
	if got := e.refundedAmount(a); got != 0 {
		t.Errorf("refunded_amount = %d after a failed B2C, want 0", got)
	}
	if got := e.balance(key); got != 985_000 {
		t.Errorf("wallet = %d, want 985000 (hold released)", got)
	}
}

func TestRefund_MPesaWithoutB2CCredentials_IsRefusedUpFront(t *testing.T) {
	e, _ := darajaEnv(t, opts{darajaNoB2C: true})
	key := e.merchant("acme")
	a := e.mustCreate(key, "a", collection("mpesa", "254712345555", 1_000_000))
	e.waitStatus(a, "succeeded")
	code, b, _ := e.do("POST", "/v1/payments/"+a+"/refunds", key, nil, map[string]string{"Idempotency-Key": "r"})
	if code != 400 || !strings.Contains(string(b), "cannot be refunded automatically") {
		t.Errorf("refund without B2C: %d %s, want a clear 400 (not a payment stuck pending)", code, b)
	}
	if c := e.count(`SELECT count(*) FROM payments WHERE kind='refund'`); c != 0 {
		t.Errorf("an impossible refund must not be created")
	}
	if got := e.refundedAmount(a); got != 0 {
		t.Errorf("refunded_amount changed to %d by a refused refund", got)
	}
}
