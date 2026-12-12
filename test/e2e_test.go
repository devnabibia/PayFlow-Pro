package test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/example/payflow/internal/db"
	"github.com/example/payflow/internal/ledger"
)

// quietLogger discards engine logs; set TEST_LOG=1 to see them while debugging.
func quietLogger() *slog.Logger {
	if os.Getenv("TEST_LOG") != "" {
		return slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// 100 parallel requests with the same Idempotency-Key => exactly one payment.
func TestIdempotency_ConcurrentDuplicates(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	body := collection("mpesa", "254712345555", 150000)

	const n = 100
	type result struct {
		code     int
		body     string
		replayed bool
	}
	results := make([]result, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			code, b, h := e.do("POST", "/v1/payments", key, body, map[string]string{"Idempotency-Key": "order-42"})
			results[i] = result{code, string(b), h.Get("Idempotent-Replayed") == "true"}
		}(i)
	}
	wg.Wait()

	replays := 0
	for i, r := range results {
		if r.code != 202 {
			t.Fatalf("request %d: status %d body %s", i, r.code, r.body)
		}
		if r.body != results[0].body {
			t.Fatalf("request %d returned a different body than request 0 (replays must be byte-identical)", i)
		}
		if r.replayed {
			replays++
		}
	}
	if replays != n-1 {
		t.Errorf("replayed responses = %d, want %d", replays, n-1)
	}
	if c := e.count(`SELECT count(*) FROM payments`); c != 1 {
		t.Fatalf("payments created = %d, want exactly 1", c)
	}
	if c := e.count(`SELECT count(*) FROM idempotency_keys`); c != 1 {
		t.Errorf("idempotency keys = %d, want 1", c)
	}

	// Same key, different body => 422, and still no second payment.
	other := collection("mpesa", "254712345555", 250000)
	code, _, _ := e.do("POST", "/v1/payments", key, other, map[string]string{"Idempotency-Key": "order-42"})
	if code != 422 {
		t.Errorf("key reuse with different body: status %d, want 422", code)
	}
	// Whitespace / field order must not matter.
	raw := []byte(`{ "destination":"254712345555", "currency":"KES","reference":"t", "amount":150000,"provider":"mpesa","kind":"collection" }`)
	code, _, h := e.do("POST", "/v1/payments", key, raw, map[string]string{"Idempotency-Key": "order-42"})
	if code != 202 || h.Get("Idempotent-Replayed") != "true" {
		t.Errorf("reordered-but-identical body should replay, got %d replayed=%q", code, h.Get("Idempotent-Replayed"))
	}
	// Missing header.
	if code, _, _ := e.do("POST", "/v1/payments", key, body, nil); code != 400 {
		t.Errorf("missing Idempotency-Key: status %d, want 400", code)
	}
	// Keys are scoped per merchant.
	key2 := e.merchant("globex")
	if code, _, h := e.do("POST", "/v1/payments", key2, body, map[string]string{"Idempotency-Key": "order-42"}); code != 202 || h.Get("Idempotent-Replayed") == "true" {
		t.Errorf("another merchant reusing the key string must get its own payment (code %d)", code)
	}
	e.assertLedgerHealthy()
}

func TestCollectionLifecycle_LedgerWebhookRefund(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	rcv := newReceiver(t)
	rcv.register(e, key)

	id := e.mustCreate(key, "k1", collection("mpesa", "254712345555", 150000))
	e.waitStatus(id, "succeeded")

	// fee = 1.5% of 150000 = 2250 => wallet gets 147750
	if got := e.balance(key); got != 147750 {
		t.Errorf("wallet = %d, want 147750", got)
	}
	if c := e.count(`SELECT count(*) FROM ledger_transactions WHERE reference=$1`, "payment:"+id+":settle"); c != 1 {
		t.Errorf("settle postings = %d, want 1", c)
	}
	var clearing, fees int64
	e.db.QueryRow(`SELECT balance FROM accounts WHERE code='provider:mpesa:clearing:KES'`).Scan(&clearing)
	e.db.QueryRow(`SELECT -balance FROM accounts WHERE code='revenue:fees:KES'`).Scan(&fees)
	if clearing != 150000 || fees != 2250 {
		t.Errorf("clearing=%d fees=%d, want 150000 and 2250", clearing, fees)
	}

	waitFor(t, 5*time.Second, "payment.succeeded webhook", func() bool { return len(rcv.successes("payment.succeeded")) > 0 })
	got := rcv.successes("payment.succeeded")
	if len(got) != 1 || !got[0].sigOK || got[0].data["id"] != id {
		t.Errorf("webhook delivery wrong: %+v", got)
	}

	// audit trail
	_, b, _ := e.do("GET", "/v1/payments/"+id, key, nil, nil)
	if !contains(string(b), `"to":"processing"`) || !contains(string(b), `"to":"succeeded"`) {
		t.Errorf("audit trail incomplete: %s", b)
	}
	// other merchants can't read it
	other := e.merchant("globex")
	if code, _, _ := e.do("GET", "/v1/payments/"+id, other, nil, nil); code != 404 {
		t.Errorf("cross-merchant read: %d, want 404", code)
	}

	// a partial refund goes back to the payer, reserves the money immediately, and is idempotent
	for i := 0; i < 2; i++ {
		code, b, _ := e.do("POST", "/v1/payments/"+id+"/refunds", key, map[string]any{"amount": 100000, "reason": "customer returned item"},
			map[string]string{"Idempotency-Key": "refund-1"})
		if code != 202 {
			t.Fatalf("refund #%d: %d %s", i, code, b)
		}
	}
	if c := e.count(`SELECT count(*) FROM payments WHERE parent_payment_id=$1`, id); c != 1 {
		t.Errorf("refund payments = %d, want 1 (idempotent)", c)
	}
	waitFor(t, 5*time.Second, "refund.succeeded webhook", func() bool { return len(rcv.successes("refund.succeeded")) == 1 })
	if got := e.balance(key); got != 47750 { // 147750 - 100000 refunded
		t.Errorf("wallet after refund = %d, want 47750", got)
	}
	e.assertLedgerHealthy()
}

// The same success callback delivered three times settles exactly once.
func TestDuplicateCallbacks_SettleOnce(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	id := e.mustCreate(key, "k1", collection("mpesa", "254712343333", 100000)) // ...3333 => 3 callbacks
	e.waitStatus(id, "succeeded")
	waitFor(t, 5*time.Second, "all 3 callbacks stored and processed", func() bool {
		return e.count(`SELECT count(*) FROM provider_callbacks WHERE processed_at IS NOT NULL`) == 3
	})
	if c := e.count(`SELECT count(*) FROM provider_callbacks WHERE result='applied'`); c != 1 {
		t.Errorf("applied = %d, want 1", c)
	}
	if c := e.count(`SELECT count(*) FROM provider_callbacks WHERE result='duplicate'`); c != 2 {
		t.Errorf("duplicates = %d, want 2", c)
	}
	if c := e.count(`SELECT count(*) FROM ledger_transactions WHERE reference LIKE 'payment:%'`); c != 1 {
		t.Errorf("ledger postings = %d, want 1", c)
	}
	if got := e.balance(key); got != 98500 { // 100000 - 1.5%
		t.Errorf("wallet = %d, want 98500", got)
	}
	e.assertLedgerHealthy()
}

// A callback that never arrives is recovered by querying the provider.
func TestDroppedCallback_RecoveredByStatusQuery(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	id := e.mustCreate(key, "k1", collection("mpesa", "254712342222", 100000)) // ...2222 => no callback
	e.waitStatus(id, "succeeded")
	if c := e.count(`SELECT count(*) FROM provider_callbacks`); c != 0 {
		t.Fatalf("expected no callbacks, got %d", c)
	}
	if c := e.count(`SELECT count(*) FROM payment_events WHERE payment_id=$1 AND reason LIKE '%(query)'`, id); c != 1 {
		t.Errorf("settlement should be attributed to the status query")
	}
	if got := e.balance(key); got != 98500 {
		t.Errorf("wallet = %d, want 98500", got)
	}
	e.assertLedgerHealthy()
}

func TestFailedCollection_AndLateSuccessBecomesDiscrepancy(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	rcv := newReceiver(t)
	rcv.register(e, key)
	id := e.mustCreate(key, "k1", collection("mpesa", "254712341111", 100000)) // ...1111 => declined
	e.waitStatus(id, "failed")
	if c := e.count(`SELECT count(*) FROM ledger_transactions WHERE reference LIKE 'payment:%'`); c != 0 {
		t.Errorf("a failed collection must not touch the ledger, got %d postings", c)
	}
	waitFor(t, 5*time.Second, "payment.failed webhook", func() bool { return len(rcv.successes("payment.failed")) == 1 })

	// A success callback now contradicts our final state: never move backwards.
	if code := e.forgeCallback("mpesa", e.providerRef(id), true, 1000); code != 200 {
		t.Fatalf("callback status %d", code)
	}
	if s := e.status(id); s != "failed" {
		t.Errorf("status moved to %s; must stay failed", s)
	}
	if c := e.count(`SELECT count(*) FROM discrepancies WHERE kind='late_success_after_failure'`); c != 1 {
		t.Errorf("expected a late_success_after_failure discrepancy")
	}
	if c := e.count(`SELECT count(*) FROM ledger_transactions WHERE reference LIKE 'payment:%'`); c != 0 {
		t.Errorf("late success must not post to the ledger")
	}
}

func TestPayouts_HoldReleaseAndInsufficientFunds(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")

	fund := e.mustCreate(key, "fund", collection("bank", "123456785555", 1_000_000))
	e.waitStatus(fund, "succeeded")
	if got := e.balance(key); got != 985_000 {
		t.Fatalf("funded wallet = %d, want 985000", got)
	}

	// success: funds are held at creation, then settled
	p1 := e.mustCreate(key, "p1", payout("123456785555", 500_000))
	if got := e.balance(key); got != 485_000 {
		t.Errorf("wallet right after payout request = %d, want 485000 (hold)", got)
	}
	e.waitStatus(p1, "succeeded")
	if got := e.balance(key); got != 485_000 {
		t.Errorf("wallet after payout success = %d, want 485000", got)
	}

	// bank declines (...1111): hold released
	p2 := e.mustCreate(key, "p2", payout("123456781111", 100_000))
	e.waitStatus(p2, "failed")
	if got := e.balance(key); got != 485_000 {
		t.Errorf("wallet after failed payout = %d, want 485000 (hold released)", got)
	}
	if c := e.count(`SELECT count(*) FROM ledger_transactions WHERE reference=$1`, "payment:"+p2+":hold-release"); c != 1 {
		t.Errorf("hold-release postings = %d, want 1", c)
	}

	// bank rejects at initiation (...0001): hold released
	p3 := e.mustCreate(key, "p3", payout("123456780001", 100_000))
	e.waitStatus(p3, "failed")
	if got := e.balance(key); got != 485_000 {
		t.Errorf("wallet after rejected payout = %d, want 485000", got)
	}

	// can't overdraw: 422, nothing created, idempotency key not consumed
	before := e.count(`SELECT count(*) FROM payments WHERE kind='payout'`)
	code, _, _ := e.do("POST", "/v1/payments", key, payout("123456785555", 9_000_000), map[string]string{"Idempotency-Key": "big"})
	if code != 422 {
		t.Errorf("overdraw status %d, want 422", code)
	}
	if after := e.count(`SELECT count(*) FROM payments WHERE kind='payout'`); after != before {
		t.Errorf("a rejected payout created a payment row")
	}
	if c := e.count(`SELECT count(*) FROM idempotency_keys WHERE key='big'`); c != 0 {
		t.Errorf("idempotency key consumed by a rolled-back request")
	}

	// the original funding payment can't be refunded in full: the merchant has spent the money
	code, b, _ := e.do("POST", "/v1/payments/"+fund+"/refunds", key, nil, map[string]string{"Idempotency-Key": "r-fund"})
	if code != 422 || !strings.Contains(string(b), "insufficient_funds") {
		t.Errorf("refunding spent funds: %d %s, want 422 insufficient_funds", code, b)
	}
	if c := e.count(`SELECT count(*) FROM payments WHERE kind='refund'`); c != 0 {
		t.Errorf("a refund that could not be funded must not exist, got %d", c)
	}
	if e.status(fund) != "succeeded" {
		t.Errorf("failed refund must leave the payment succeeded")
	}
	// payouts themselves aren't refundable
	if code, _, _ := e.do("POST", "/v1/payments/"+p1+"/refunds", key, nil, map[string]string{"Idempotency-Key": "r-p1"}); code != 409 {
		t.Errorf("refunding a payout: %d, want 409", code)
	}
	e.assertLedgerHealthy()
}

func TestWebhook_RetriesThenSucceeds(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	rcv := newReceiver(t)
	rcv.failN.Store(2) // first two attempts get HTTP 500
	rcv.register(e, key)

	id := e.mustCreate(key, "k1", collection("mpesa", "254712345555", 100000))
	e.waitStatus(id, "succeeded")
	waitFor(t, 10*time.Second, "webhook delivered after retries", func() bool {
		return e.count(`SELECT count(*) FROM webhook_deliveries WHERE status='delivered'`) == 1
	})
	if a := e.count(`SELECT attempts FROM webhook_deliveries`); a != 3 {
		t.Errorf("attempts = %d, want 3", a)
	}
	rcv.mu.Lock()
	defer rcv.mu.Unlock()
	if len(rcv.got) != 3 {
		t.Fatalf("receiver saw %d requests, want 3", len(rcv.got))
	}
	for _, g := range rcv.got {
		if !g.sigOK {
			t.Error("every attempt must carry a valid signature")
		}
		if g.eventID != rcv.got[0].eventID {
			t.Error("retries must reuse the same event id so receivers can dedupe")
		}
	}
}

func TestWebhook_DeadLetterAndManualRetry(t *testing.T) {
	e := newEnv(t, opts{webhookAttempts: 3})
	key := e.merchant("acme")
	rcv := newReceiver(t)
	rcv.healthy.Store(false)
	rcv.register(e, key)

	id := e.mustCreate(key, "k1", collection("mpesa", "254712345555", 100000))
	e.waitStatus(id, "succeeded")
	waitFor(t, 10*time.Second, "delivery dead-lettered", func() bool {
		return e.count(`SELECT count(*) FROM webhook_deliveries WHERE status='dead'`) == 1
	})
	if a := e.count(`SELECT attempts FROM webhook_deliveries`); a != 3 {
		t.Errorf("attempts = %d, want max 3", a)
	}

	rcv.healthy.Store(true)
	_, b, _ := e.do("GET", "/v1/webhook-deliveries?status=dead", key, nil, nil)
	var out struct{ Data []struct{ ID string } }
	if err := jsonUnmarshal(b, &out); err != nil || len(out.Data) != 1 {
		t.Fatalf("listing dead deliveries: %s", b)
	}
	if code, _, _ := e.do("POST", "/v1/webhook-deliveries/"+out.Data[0].ID+"/retry", key, nil, nil); code != 202 {
		t.Fatalf("retry status %d", code)
	}
	waitFor(t, 10*time.Second, "manual retry delivered", func() bool {
		return e.count(`SELECT count(*) FROM webhook_deliveries WHERE status='delivered'`) == 1
	})
}

// A worker that claims a delivery and then dies leaves attempts bumped and a lease
// in the future. Nothing is lost: when the lease expires another worker delivers it.
func TestWebhook_CrashedWorkerLeaseRecovers(t *testing.T) {
	e := newEnv(t, opts{webhookLease: 600 * time.Millisecond})
	key := e.merchant("acme")
	rcv := newReceiver(t)
	rcv.register(e, key)

	// State exactly as left behind by a claim whose worker died mid-delivery.
	var ev string
	if err := e.db.QueryRow(`INSERT INTO webhook_events (merchant_id, type, payload) VALUES ('acme','payment.succeeded','{"id":"x"}') RETURNING id`).Scan(&ev); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO webhook_deliveries (event_id, endpoint_id, attempts, next_attempt_at)
		SELECT $1, id, 1, now() + interval '600 milliseconds' FROM webhook_endpoints`, ev); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	if n := rcv.calls.Load(); n != 0 {
		t.Fatalf("delivered while the lease was still held (%d calls)", n)
	}
	waitFor(t, 5*time.Second, "delivery after lease expiry", func() bool {
		return e.count(`SELECT count(*) FROM webhook_deliveries WHERE status='delivered'`) == 1
	})
	if a := e.count(`SELECT attempts FROM webhook_deliveries`); a != 2 {
		t.Errorf("attempts = %d, want 2", a)
	}
}

func TestCallbackAuthAndAmountMismatch(t *testing.T) {
	e := newEnv(t, opts{firstStatusWait: 5 * time.Second})
	key := e.merchant("acme")

	// wrong token / unknown provider / garbage body
	if code, _, _ := e.do("POST", "/v1/callbacks/mpesa/deadbeef", "", []byte(`{}`), nil); code != 404 {
		t.Errorf("wrong token: %d, want 404", code)
	}
	if code, _, _ := e.do("POST", "/v1/callbacks/nope/"+e.cfg.CallbackToken("nope"), "", []byte(`{}`), nil); code != 404 {
		t.Errorf("unknown provider: %d, want 404", code)
	}
	path := "/v1/callbacks/mpesa/" + e.cfg.CallbackToken("mpesa")
	if code, _, _ := e.do("POST", path, "", []byte(`garbage`), nil); code != 400 {
		t.Errorf("garbage body: %d, want 400", code)
	}

	id := e.mustCreate(key, "k1", collection("mpesa", "254712342222", 150000)) // callback dropped by provider
	waitFor(t, 5*time.Second, "processing", func() bool { return e.status(id) == "processing" })

	// A "success" for the wrong amount (KES 9,999 vs 1,500) must NOT settle the payment.
	if code := e.forgeCallback("mpesa", e.providerRef(id), true, 9999); code != 200 {
		t.Fatalf("callback status %d", code)
	}
	if c := e.count(`SELECT count(*) FROM discrepancies WHERE kind='callback_amount_mismatch'`); c != 1 {
		t.Errorf("expected callback_amount_mismatch discrepancy")
	}
	if s := e.status(id); s != "processing" {
		t.Errorf("status = %s, want processing (parked for review)", s)
	}
	if c := e.count(`SELECT count(*) FROM provider_callbacks WHERE result='amount_mismatch'`); c != 1 {
		t.Errorf("inbox row should record amount_mismatch")
	}
}

// A callback that arrives before we know its provider_ref is stored in the inbox
// and applied once the payment catches up.
func TestEarlyCallback_ReplayedFromInbox(t *testing.T) {
	e := newEnv(t, opts{firstStatusWait: time.Minute})
	key := e.merchant("acme")

	if code := e.forgeCallback("mpesa", "ws_CO_FUTURE", true, 1500); code != 200 {
		t.Fatalf("callback status %d", code)
	}
	if c := e.count(`SELECT count(*) FROM provider_callbacks WHERE processed_at IS NULL`); c != 1 {
		t.Fatalf("early callback must be stored unprocessed, got %d", c)
	}
	id := e.mustCreate(key, "k1", collection("mpesa", "254712342222", 150000))
	waitFor(t, 5*time.Second, "processing", func() bool { return e.status(id) == "processing" })
	if _, err := e.db.Exec(`UPDATE payments SET provider_ref='ws_CO_FUTURE' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	e.waitStatus(id, "succeeded") // replayer runs every 5s
	e.assertLedgerHealthy()
}

func TestReconciliation(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	var ids []string
	for i := 0; i < 4; i++ {
		ids = append(ids, e.mustCreate(key, fmt.Sprint("k", i), collection("bank", "123456785555", int64(100000*(i+1)))))
	}
	refs := make([]string, 4)
	for i, id := range ids {
		e.waitStatus(id, "succeeded")
		refs[i] = e.providerRef(id)
	}
	bank := e.sims["bank"]
	must(t, bank.Tamper(refs[0], "amount")) // provider shows +100
	must(t, bank.Tamper(refs[1], "drop"))   // provider never lists it
	must(t, bank.Tamper(refs[2], "dup"))    // provider lists it twice
	// refs[3] is clean. Also: money the provider moved that we know nothing about.
	code, b, _ := e.do("POST", "/admin/reconciliation/statements/bank", e.admin, map[string]any{
		"batch": "manual-1",
		"lines": []map[string]any{{"ref": "BNKUNKNOWN", "receipt": "X1", "amount": 5000, "currency": "KES", "occurred_at": time.Now().UTC().Format(time.RFC3339)}},
	}, nil)
	if code != 200 {
		t.Fatalf("ingest: %d %s", code, b)
	}

	run := func() map[string]any {
		code, b, _ := e.do("POST", "/admin/reconciliation/run?provider=bank&grace_seconds=0", e.admin, nil, nil)
		if code != 200 {
			t.Fatalf("run: %d %s", code, b)
		}
		var rep map[string]any
		jsonUnmarshal(b, &rep)
		return rep
	}
	rep := run()
	if rep["ledger_ok"] != true {
		t.Errorf("ledger should be healthy: %v", rep)
	}
	if n := rep["new_discrepancies"].(float64); n != 4 {
		t.Errorf("new discrepancies = %v, want 4: %v", n, rep["found"])
	}
	for kind, subject := range map[string]string{
		"amount_mismatch":       refs[0],
		"missing_at_provider":   ids[1],
		"duplicate_at_provider": refs[2],
		"missing_in_ledger":     "BNKUNKNOWN",
	} {
		if c := e.count(`SELECT count(*) FROM discrepancies WHERE kind=$1 AND subject=$2`, kind, subject); c != 1 {
			t.Errorf("missing %s for %s", kind, subject)
		}
	}
	if c := e.count(`SELECT count(*) FROM discrepancies WHERE subject=$1 OR subject=$2`, refs[3], ids[3]); c != 0 {
		t.Errorf("the clean payment was flagged")
	}
	// Re-running must not duplicate findings or invent new ones.
	if n := run()["new_discrepancies"].(float64); n != 0 {
		t.Errorf("re-run found %v new discrepancies, want 0", n)
	}
	if c := e.count(`SELECT count(*) FROM discrepancies`); c != 4 {
		t.Errorf("total discrepancies = %d, want 4", c)
	}
}

// ---------------------------------------------------------------- ledger --

func TestLedger_DatabaseEnforcesInvariants(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	mk := func(code, side string, overdraft bool) {
		err := db.InTx(ctx, e.db, func(tx *sql.Tx) error {
			typ := "asset"
			if side == "C" {
				typ = "liability"
			}
			return ledger.EnsureAccount(ctx, tx, ledger.AccountSpec{Code: code, Name: code, Type: typ, NormalSide: side, Currency: "KES", AllowOverdraft: overdraft})
		})
		must(t, err)
	}
	mk("a", "D", true)
	mk("b", "C", true)
	mk("strict", "C", false)

	t.Run("unbalanced transaction cannot commit", func(t *testing.T) {
		tx, _ := e.db.Begin()
		var txid string
		must(t, tx.QueryRow(`INSERT INTO ledger_transactions (reference, description) VALUES ('bad','x') RETURNING id`).Scan(&txid))
		_, err := tx.Exec(`INSERT INTO ledger_entries (transaction_id, account_id, amount)
			VALUES ($1,(SELECT id FROM accounts WHERE code='a'),100), ($1,(SELECT id FROM accounts WHERE code='b'),-90)`, txid)
		must(t, err)
		if err := tx.Commit(); !db.IsCode(err, "23514") {
			t.Fatalf("commit of unbalanced tx: %v, want check violation 23514", err)
		}
	})

	t.Run("entries are immutable", func(t *testing.T) {
		must(t, db.InTx(ctx, e.db, func(tx *sql.Tx) error {
			_, err := ledger.Post(ctx, tx, ledger.Posting{Reference: "imm", Description: "x", Currency: "KES",
				Entries: []ledger.Entry{{Account: "a", Amount: 10}, {Account: "b", Amount: -10}}})
			return err
		}))
		if _, err := e.db.Exec(`UPDATE ledger_entries SET amount = 999`); !db.IsCode(err, "55000") {
			t.Errorf("UPDATE: %v, want 55000", err)
		}
		if _, err := e.db.Exec(`DELETE FROM ledger_entries`); !db.IsCode(err, "55000") {
			t.Errorf("DELETE: %v, want 55000", err)
		}
		if _, err := e.db.Exec(`DELETE FROM ledger_transactions`); !db.IsCode(err, "55000") {
			t.Errorf("DELETE tx: %v, want 55000", err)
		}
	})

	t.Run("overdraft rejected", func(t *testing.T) {
		err := db.InTx(ctx, e.db, func(tx *sql.Tx) error {
			_, err := ledger.Post(ctx, tx, ledger.Posting{Reference: "od", Description: "x", Currency: "KES",
				Entries: []ledger.Entry{{Account: "strict", Amount: 100}, {Account: "a", Amount: -100}}})
			return err
		})
		if !errors.Is(err, ledger.ErrInsufficientFunds) {
			t.Fatalf("got %v, want ErrInsufficientFunds", err)
		}
	})

	t.Run("concurrent postings keep balances exact", func(t *testing.T) {
		const n = 60
		var wg sync.WaitGroup
		errs := make(chan error, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				errs <- db.InTx(ctx, e.db, func(tx *sql.Tx) error {
					_, err := ledger.Post(ctx, tx, ledger.Posting{Reference: fmt.Sprint("c", i), Description: "x", Currency: "KES",
						Entries: []ledger.Entry{{Account: "a", Amount: 7}, {Account: "b", Amount: -7}}})
					return err
				})
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			must(t, err)
		}
		var a int64
		e.db.QueryRow(`SELECT balance FROM accounts WHERE code='a'`).Scan(&a)
		if a != 10+7*n {
			t.Errorf("balance a = %d, want %d", a, 10+7*n)
		}
		e.assertLedgerHealthy()
	})

	t.Run("a reference can be posted only once, even concurrently", func(t *testing.T) {
		var wg sync.WaitGroup
		var mu sync.Mutex
		ok, dup := 0, 0
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := db.InTx(ctx, e.db, func(tx *sql.Tx) error {
					_, err := ledger.Post(ctx, tx, ledger.Posting{Reference: "once", Description: "x", Currency: "KES",
						Entries: []ledger.Entry{{Account: "a", Amount: 1}, {Account: "b", Amount: -1}}})
					return err
				})
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					ok++
				case errors.Is(err, ledger.ErrDuplicateReference):
					dup++
				default:
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if ok != 1 || dup != 19 {
			t.Errorf("ok=%d dup=%d, want 1 and 19", ok, dup)
		}
		e.assertLedgerHealthy()
	})
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
