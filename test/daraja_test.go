package test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/example/payflow/internal/provider"
)

// These tests run the REAL provider.MPesa adapter through the whole engine against a
// Daraja-faithful mock (see daraja_mock_test.go). They cannot prove Safaricom's live
// sandbox behaves identically, but they exercise every HTTP path in the adapter.

func darajaEnv(t *testing.T, o ...opts) (*env, *mockDaraja) {
	m := newMockDaraja(t)
	op := opts{}
	if len(o) > 0 {
		op = o[0]
	}
	op.daraja = m
	return newEnv(t, op), m
}

func TestDaraja_STKPush_EndToEnd(t *testing.T) {
	e, m := darajaEnv(t)
	key := e.merchant("acme")
	body := collection("mpesa", "254712345555", 150000)
	body["reference"] = "INVOICE-2026-0001" // longer than Daraja's 12-char AccountReference limit
	body["description"] = "Order #1001 for the shop"
	id := e.mustCreate(key, "k1", body)
	e.waitStatus(id, "succeeded")

	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.pushes) != 1 {
		t.Fatalf("STK pushes sent = %d, want 1", len(m.pushes))
	}
	p := m.pushes[0]
	if p["Amount"] != float64(1500) {
		t.Errorf("Amount sent = %v, want 1500 (whole shillings, not minor units)", p["Amount"])
	}
	if p["PhoneNumber"] != "254712345555" || p["PartyA"] != "254712345555" || p["PartyB"] != m.shortcode {
		t.Errorf("party fields wrong: %v", p)
	}
	if p["CallBackURL"] != e.cfg.CallbackURL("mpesa") {
		t.Errorf("CallBackURL = %v", p["CallBackURL"])
	}
	if ref := p["AccountReference"].(string); len(ref) > 12 || ref == "" {
		t.Errorf("AccountReference %q violates Daraja's 12 char limit", ref)
	}
	if d := p["TransactionDesc"].(string); len(d) > 13 || d == "" {
		t.Errorf("TransactionDesc %q violates Daraja's 13 char limit", d)
	}
	var receipt string
	e.db.QueryRow(`SELECT provider_receipt FROM payments WHERE id=$1`, id).Scan(&receipt)
	if receipt == "" || !strings.HasPrefix(receipt, "SIM") {
		t.Errorf("M-Pesa receipt from the callback was not stored: %q", receipt)
	}
	if got := e.balance(key); got != 147750 {
		t.Errorf("wallet = %d, want 147750", got)
	}
	e.assertLedgerHealthy()
}

func TestDaraja_CustomerDeclinesOrCancels(t *testing.T) {
	e, _ := darajaEnv(t)
	key := e.merchant("acme")
	for dest, want := range map[string]string{"254712341111": "insufficient", "254712344444": "cancelled"} {
		id := e.mustCreate(key, "k-"+dest, collection("mpesa", dest, 100000))
		e.waitStatus(id, "failed")
		var reason string
		e.db.QueryRow(`SELECT failure_reason FROM payments WHERE id=$1`, id).Scan(&reason)
		if !strings.Contains(strings.ToLower(reason), want) {
			t.Errorf("%s: failure_reason = %q, want it to mention %q", dest, reason, want)
		}
	}
	if c := e.count(`SELECT count(*) FROM ledger_transactions WHERE reference LIKE 'payment:%'`); c != 0 {
		t.Errorf("failed STK pushes must not touch the ledger")
	}
}

func TestDaraja_DuplicateCallbackSettlesOnce(t *testing.T) {
	e, _ := darajaEnv(t)
	key := e.merchant("acme")
	id := e.mustCreate(key, "k1", collection("mpesa", "254712343333", 100000))
	e.waitStatus(id, "succeeded")
	waitFor(t, 5*time.Second, "both callbacks processed", func() bool {
		return e.count(`SELECT count(*) FROM provider_callbacks WHERE processed_at IS NOT NULL`) == 2
	})
	if c := e.count(`SELECT count(*) FROM ledger_transactions WHERE reference LIKE 'payment:%'`); c != 1 {
		t.Errorf("settlements = %d, want 1", c)
	}
	if got := e.balance(key); got != 98500 {
		t.Errorf("wallet = %d, want 98500", got)
	}
}

// Safaricom's callback is lost. The STK Query API answers HTTP 500 "being processed"
// while the customer is deciding, then the final ResultCode.
func TestDaraja_LostCallback_STKQueryFallback(t *testing.T) {
	e, m := darajaEnv(t)
	m.callbackDelay = 2500 * time.Millisecond // the status poller idles for up to 1s between passes, so span several
	key := e.merchant("acme")
	id := e.mustCreate(key, "k1", collection("mpesa", "254712342222", 100000))
	e.waitStatus(id, "succeeded")

	_, _, queries := m.stats()
	if queries < 2 {
		t.Errorf("queries = %d; the 'being processed' 500 must be treated as pending and polled again", queries)
	}
	m.mu.Lock()
	ok := m.queryPasswordsOK
	m.mu.Unlock()
	if ok != queries {
		t.Errorf("%d of %d queries had a valid Daraja password", ok, queries)
	}
	if c := e.count(`SELECT count(*) FROM payment_events WHERE payment_id=$1 AND reason LIKE '%(query)'`, id); c != 1 {
		t.Errorf("settlement should be attributed to the status query")
	}
	if got := e.balance(key); got != 98500 {
		t.Errorf("wallet = %d, want 98500", got)
	}
	e.assertLedgerHealthy()
}

func TestDaraja_CallbackWithWrongAmountIsParked(t *testing.T) {
	e, _ := darajaEnv(t, opts{firstStatusWait: 10 * time.Second})
	key := e.merchant("acme")
	id := e.mustCreate(key, "k1", collection("mpesa", "254712346666", 150000)) // callback says KES 1,550
	waitFor(t, 5*time.Second, "discrepancy", func() bool {
		return e.count(`SELECT count(*) FROM discrepancies WHERE kind='callback_amount_mismatch'`) == 1
	})
	if s := e.status(id); s != "processing" {
		t.Errorf("status = %s, want processing", s)
	}
	if e.count(`SELECT count(*) FROM ledger_transactions WHERE reference LIKE 'payment:%'`) != 0 {
		t.Errorf("a mismatched callback must not post to the ledger")
	}
}

func TestDaraja_OAuthTokenCachedAndRefreshedAfterRevocation(t *testing.T) {
	e, m := darajaEnv(t)
	key := e.merchant("acme")
	a := e.mustCreate(key, "a", collection("mpesa", "254712345555", 100000))
	b := e.mustCreate(key, "b", collection("mpesa", "254712345555", 100000))
	e.waitStatus(a, "succeeded")
	e.waitStatus(b, "succeeded")
	if oauth, _, _ := m.stats(); oauth != 1 {
		t.Errorf("oauth calls = %d for two payments, want 1 (token must be cached)", oauth)
	}

	// Safaricom invalidates the token before its stated expiry: the next call gets
	// 401 "Invalid Access Token". That is transient, not a rejected payment.
	m.revokeTokens()
	c := e.mustCreate(key, "c", collection("mpesa", "254712345555", 100000))
	e.waitStatus(c, "succeeded")
	if oauth, _, _ := m.stats(); oauth != 2 {
		t.Errorf("oauth calls = %d, want 2 (one refresh after revocation)", oauth)
	}
}

func TestDaraja_TransientErrorsAreRetried(t *testing.T) {
	e, m := darajaEnv(t)
	m.mu.Lock()
	m.failNextPushes = []int{503, 429, 503} // outage, rate limit, outage: all provably NOT accepted
	m.mu.Unlock()
	key := e.merchant("acme")
	id := e.mustCreate(key, "k1", collection("mpesa", "254712345555", 100000))
	e.waitStatus(id, "succeeded")
	if _, pushes, _ := m.stats(); pushes != 4 {
		t.Errorf("push attempts = %d, want 4 (3 retryable failures + 1 success)", pushes)
	}
	if c := e.count(`SELECT count(*) FROM ledger_transactions WHERE reference LIKE 'payment:%'`); c != 1 {
		t.Errorf("settlements = %d, want 1", c)
	}
}

// A permanent 4xx from Daraja (here: wrong passkey => "Invalid Password") must fail the
// payment visibly instead of retrying forever.
func TestDaraja_MisconfigurationFailsFast(t *testing.T) {
	e, m := darajaEnv(t)
	m.mu.Lock()
	m.passkey = "a-different-passkey"
	m.mu.Unlock()
	key := e.merchant("acme")
	id := e.mustCreate(key, "k1", collection("mpesa", "254712345555", 100000))
	e.waitStatus(id, "failed")
	var reason string
	e.db.QueryRow(`SELECT failure_reason FROM payments WHERE id=$1`, id).Scan(&reason)
	if !strings.Contains(reason, "Password") {
		t.Errorf("failure_reason = %q, want Daraja's error surfaced", reason)
	}
	if _, pushes, _ := m.stats(); pushes != 1 {
		t.Errorf("push attempts = %d; a permanent 4xx must not be retried", pushes)
	}
}

func TestDaraja_AdapterErrorClassification(t *testing.T) {
	m := newMockDaraja(t)
	cfg := provider.MPesaConfig{BaseURL: m.srv.URL, ConsumerKey: m.key, ConsumerSecret: "WRONG", ShortCode: m.shortcode, PassKey: m.passkey, CallbackURL: "http://x/cb"}
	req := provider.InitRequest{PaymentID: "p", Amount: 100000, Currency: "KES", Destination: "254712345555", Reference: "R"}

	// bad OAuth credentials: an operator problem, never a "rejected payment"
	_, err := provider.NewMPesa(cfg).Collect(context.Background(), req)
	var rej *provider.RejectedError
	if err == nil || errors.As(err, &rej) {
		t.Errorf("bad oauth credentials: err=%v, want a retryable (non-Rejected) error", err)
	}

	// payouts are unsupported on this adapter
	cfg.ConsumerSecret = m.secret
	if _, err := provider.NewMPesa(cfg).Payout(context.Background(), req); !errors.Is(err, provider.ErrUnsupported) {
		t.Errorf("payout err = %v, want ErrUnsupported", err)
	}

	// a well-formed request is accepted and returns a CheckoutRequestID
	res, err := provider.NewMPesa(cfg).Collect(context.Background(), req)
	if err != nil || !strings.HasPrefix(res.Ref, "ws_CO_") {
		t.Errorf("collect: %v %+v", err, res)
	}
}

// The dangerous case: Daraja receives the STK push, but our HTTP call times out. We
// cannot know whether the customer was prompted. A blind retry would prompt them twice.
func TestDaraja_AmbiguousInitiation_NotRetried(t *testing.T) {
	e, m := darajaEnv(t, opts{darajaTimeout: 300 * time.Millisecond})
	m.mu.Lock()
	m.hangNext, m.hangFor = 1, 900*time.Millisecond
	m.mu.Unlock()
	key := e.merchant("acme")
	id := e.mustCreate(key, "k1", collection("mpesa", "254712345555", 100000))
	e.waitStatus(id, "failed")

	var reason string
	e.db.QueryRow(`SELECT failure_reason FROM payments WHERE id=$1`, id).Scan(&reason)
	if !strings.Contains(reason, "unknown") {
		t.Errorf("failure_reason = %q, want it to say the outcome is unknown", reason)
	}
	if c := e.count(`SELECT count(*) FROM discrepancies WHERE kind='ambiguous_initiation' AND payment_id=$1`, id); c != 1 {
		t.Errorf("expected an ambiguous_initiation discrepancy for ops to check")
	}
	// Give any (wrong) retry time to happen, then count what Daraja actually received.
	time.Sleep(1500 * time.Millisecond)
	m.mu.Lock()
	pushes := len(m.pushes)
	m.mu.Unlock()
	if pushes != 1 {
		t.Errorf("Daraja received %d STK pushes, want exactly 1 (no blind retry => no double prompt)", pushes)
	}
	// The customer DID get prompted and pays: the callback has no matching payment and
	// must be kept (not dropped, not mis-applied) for reconciliation.
	waitFor(t, 5*time.Second, "orphan callback stored", func() bool {
		return e.count(`SELECT count(*) FROM provider_callbacks WHERE processed_at IS NULL`) == 1
	})
	if e.count(`SELECT count(*) FROM ledger_transactions WHERE reference LIKE 'payment:%'`) != 0 {
		t.Errorf("an orphan callback must not post to the ledger")
	}
	// The merchant can safely start a fresh payment.
	id2 := e.mustCreate(key, "k2", collection("mpesa", "254712345555", 100000))
	e.waitStatus(id2, "succeeded")
}

func TestDaraja_GatewayErrorsAreAmbiguousToo(t *testing.T) {
	e, m := darajaEnv(t)
	m.mu.Lock()
	m.failNextPushes = []int{504}
	m.mu.Unlock()
	key := e.merchant("acme")
	id := e.mustCreate(key, "k1", collection("mpesa", "254712345555", 100000))
	e.waitStatus(id, "failed")
	if _, pushes, _ := m.stats(); pushes != 1 {
		t.Errorf("push attempts = %d, want 1", pushes)
	}
	if c := e.count(`SELECT count(*) FROM discrepancies WHERE kind='ambiguous_initiation'`); c != 1 {
		t.Errorf("expected ambiguous_initiation discrepancy")
	}
}

func TestDaraja_ErrorClassification_DialVersusTimeout(t *testing.T) {
	var amb *provider.AmbiguousError
	req := provider.InitRequest{PaymentID: "p", Amount: 100000, Currency: "KES", Destination: "254712345555", Reference: "R"}

	// server down: we never connected, so a retry is safe => NOT ambiguous
	m := newMockDaraja(t)
	cfg := provider.MPesaConfig{BaseURL: m.srv.URL, ConsumerKey: m.key, ConsumerSecret: m.secret, ShortCode: m.shortcode, PassKey: m.passkey, CallbackURL: "http://x/cb"}
	mp := provider.NewMPesa(cfg)
	if _, err := mp.Collect(context.Background(), req); err != nil {
		t.Fatal(err) // also warms the OAuth token so the next failure is on the push itself
	}
	m.srv.Close()
	if _, err := mp.Collect(context.Background(), req); err == nil || errors.As(err, &amb) {
		t.Errorf("connection refused: err=%v, want a plain retryable error", err)
	}

	// request delivered but response too slow => ambiguous
	m2 := newMockDaraja(t)
	m2.hangNext, m2.hangFor = 1, 700*time.Millisecond
	cfg.BaseURL, cfg.Timeout, cfg.ConsumerSecret = m2.srv.URL, 250*time.Millisecond, m2.secret
	if _, err := provider.NewMPesa(cfg).Collect(context.Background(), req); !errors.As(err, &amb) {
		t.Errorf("client timeout: err=%v, want AmbiguousError", err)
	}
}
