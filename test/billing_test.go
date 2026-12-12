package test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/example/payflow/internal/billing"
	"github.com/example/payflow/internal/reports"
)

func thisMonth() string { return time.Now().In(reports.Location).Format("2006-01") }

func subscriptionPlan(e *env) {
	e.t.Helper()
	plan := map[string]any{"name": "Growth", "monthly_fee": 500_000, "active": true, "rules": []map[string]any{
		{"provider": "*", "kind": "collection", "bps": 100}, {"provider": "*", "kind": "payout", "fixed": 0}}}
	if c, b := e.adm("PUT", "/admin/plans/growth", plan); c != 200 {
		e.t.Fatalf("plan: %d %v", c, b)
	}
}

func (e *env) runBilling(period string) map[string]any {
	e.t.Helper()
	c, b := e.adm("POST", "/admin/billing/run?period="+period, nil)
	if c != 200 {
		e.t.Fatalf("billing: %d %v", c, b)
	}
	return b
}

func TestBilling_SubscriptionInvoicedOnceAndCollectedFromBalance(t *testing.T) {
	e := newEnv(t)
	subscriptionPlan(e)
	key := e.merchant("acme")
	rcv := newReceiver(t)
	rcv.register(e, key)
	free := e.merchant("free-co") // standard plan: no subscription
	_ = free
	e.adm("PATCH", "/admin/merchants/acme", map[string]any{"plan_id": "growth"})
	e.waitStatus(e.mustCreate(key, "a", collection("mpesa", "254712349999", 1_000_000)), "succeeded") // fee 10,000 -> wallet 990,000
	e.merchant("poor-co")
	e.adm("PATCH", "/admin/merchants/poor-co", map[string]any{"plan_id": "growth"})

	res := e.runBilling(thisMonth())
	if res["issued"] != float64(2) || res["paid"] != float64(1) || res["still_open"] != float64(1) {
		t.Fatalf("billing run = %v, want issued 2 (acme, poor-co), paid 1, open 1", res)
	}
	if got := e.balance(key); got != 490_000 { // 990,000 - 500,000
		t.Errorf("wallet after the subscription = %d, want 490000", got)
	}
	var rev int64
	e.db.QueryRow(`SELECT -balance FROM accounts WHERE code='revenue:subscriptions:KES'`).Scan(&rev)
	if rev != 500_000 {
		t.Errorf("subscription revenue = %d, want 500000", rev)
	}
	waitFor(t, 5*time.Second, "invoice.paid webhook", func() bool { return len(rcv.successes("invoice.paid")) == 1 })

	// acme's invoice reports the transaction fees already deducted that month (informational)
	_, ib, _ := e.do("GET", "/v1/invoices", key, nil, nil)
	if got := jm(ib)["data"].([]any)[0].(map[string]any)["transaction_fees"]; got != float64(10_000) {
		t.Errorf("transaction_fees on the invoice = %v, want 10000", got)
	}

	// the merchant who cannot pay is NOT pushed negative; the invoice waits
	if c := e.count(`SELECT count(*) FROM invoices WHERE merchant_id='poor-co' AND status='open' AND attempts=1`); c != 1 {
		t.Errorf("the unaffordable invoice should be open with one recorded attempt")
	}
	if c := e.count(`SELECT count(*) FROM ledger_entries e JOIN accounts a ON a.id=e.account_id WHERE a.code='merchant:poor-co:wallet:KES'`); c != 0 {
		t.Errorf("an unpaid invoice left ledger entries on the merchant's wallet")
	}
	// the merchant on the free plan is never invoiced
	if c := e.count(`SELECT count(*) FROM invoices WHERE merchant_id='free-co'`); c != 0 {
		t.Errorf("a zero-fee plan was invoiced")
	}

	// running billing again changes nothing for acme (idempotent) but retries poor-co
	res = e.runBilling(thisMonth())
	if res["issued"] != float64(0) || res["paid"] != float64(0) {
		t.Errorf("re-running billing = %v, want nothing new", res)
	}
	if got := e.balance(key); got != 490_000 {
		t.Errorf("double charge! wallet = %d", got)
	}

}

func TestBilling_ConcurrentRunsChargeExactlyOnce(t *testing.T) {
	e := newEnv(t)
	subscriptionPlan(e)
	key := e.merchant("acme")
	e.adm("PATCH", "/admin/merchants/acme", map[string]any{"plan_id": "growth"})
	e.waitStatus(e.mustCreate(key, "a", collection("mpesa", "254712349999", 2_000_000)), "succeeded")
	before := e.balance(key)

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			billing.Run(context.Background(), e.db, quietLogger(), thisMonth(), "KES")
		}()
	}
	wg.Wait()
	if got := e.balance(key); got != before-500_000 {
		t.Errorf("wallet = %d after 10 concurrent billing runs, want exactly one charge (%d)", got, before-500_000)
	}
	if c := e.count(`SELECT count(*) FROM invoices WHERE status='paid'`); c != 1 {
		t.Errorf("paid invoices = %d, want 1", c)
	}
	if c := e.count(`SELECT count(*) FROM ledger_transactions WHERE reference LIKE 'invoice:%'`); c != 1 {
		t.Errorf("invoice postings = %d, want 1", c)
	}
	e.assertLedgerHealthy()
}

func TestBilling_OpenInvoiceCollectedAfterFundsArriveAndVisibleToMerchant(t *testing.T) {
	e := newEnv(t)
	subscriptionPlan(e)
	key := e.merchant("acme")
	e.adm("PATCH", "/admin/merchants/acme", map[string]any{"plan_id": "growth"})
	if r := e.runBilling(thisMonth()); r["still_open"] != float64(1) {
		t.Fatalf("expected an unpaid invoice: %v", r)
	}
	_, lb, _ := e.do("GET", "/v1/invoices", key, nil, nil)
	inv := jm(lb)["data"].([]any)[0].(map[string]any)
	if inv["status"] != "open" || inv["subscription_fee"] != float64(500_000) || inv["period"] != thisMonth() {
		t.Fatalf("invoice = %v", inv)
	}
	id := inv["id"].(string)

	// money arrives, the next run collects it
	e.waitStatus(e.mustCreate(key, "a", collection("mpesa", "254712349999", 1_000_000)), "succeeded")
	if r := e.runBilling(thisMonth()); r["paid"] != float64(1) || r["issued"] != float64(0) {
		t.Errorf("collecting the open invoice: %v", r)
	}
	_, gb, _ := e.do("GET", "/v1/invoices/"+id, key, nil, nil)
	got := jm(gb)
	if got["status"] != "paid" || got["paid_at"] == nil {
		t.Errorf("invoice after collection: %v", got)
	}
	// the informational fee total is a snapshot taken when the invoice was issued (before this
	// month's collection existed), and collecting must not recompute or re-charge it
	if got["transaction_fees"] != float64(0) {
		t.Errorf("transaction_fees = %v, want the issue-time snapshot 0", got["transaction_fees"])
	}
	// other merchants cannot read it; a paid invoice cannot be voided
	if c, _, _ := e.do("GET", "/v1/invoices/"+id, e.merchant("snoop"), nil, nil); c != 404 {
		t.Errorf("cross-merchant invoice read: %d", c)
	}
	if c, _ := e.adm("POST", "/admin/invoices/"+id+"/void", nil); c != 404 {
		t.Errorf("voiding a paid invoice: %d, want 404", c)
	}
	e.assertLedgerHealthy()
}

func TestBilling_VoidAndValidation(t *testing.T) {
	e := newEnv(t)
	subscriptionPlan(e)
	key := e.merchant("acme")
	e.adm("PATCH", "/admin/merchants/acme", map[string]any{"plan_id": "growth"})
	e.runBilling(thisMonth())
	_, lb, _ := e.do("GET", "/v1/invoices", key, nil, nil)
	id := jm(lb)["data"].([]any)[0].(map[string]any)["id"].(string)
	if c, _ := e.adm("POST", "/admin/invoices/"+id+"/void", nil); c != 200 {
		t.Fatalf("void: %d", c)
	}
	e.waitStatus(e.mustCreate(key, "a", collection("mpesa", "254712349999", 1_000_000)), "succeeded")
	e.runBilling(thisMonth())
	if got := e.balance(key); got != 990_000 {
		t.Errorf("a voided invoice was collected: wallet %d", got)
	}
	for _, p := range []string{"2026-13", "nonsense", "202612"} {
		if c, _ := e.adm("POST", "/admin/billing/run?period="+p, nil); c != 400 {
			t.Errorf("period %q: %d, want 400", p, c)
		}
	}
	// a suspended merchant is not billed
	e.merchant("sus")
	e.adm("PATCH", "/admin/merchants/sus", map[string]any{"plan_id": "growth", "status": "suspended"})
	e.runBilling(thisMonth())
	if c := e.count(`SELECT count(*) FROM invoices WHERE merchant_id='sus'`); c != 0 {
		t.Errorf("a suspended merchant was invoiced")
	}
	if !strings.Contains(billing.PreviousPeriod(time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)), "2025-12") {
		t.Errorf("PreviousPeriod wrong across a year boundary: %s", billing.PreviousPeriod(time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)))
	}
	// EAT is UTC+3: 22:00 UTC on 31 Dec is already 1 Jan in Nairobi, so the previous month is December
	if got := billing.PreviousPeriod(time.Date(2025, 12, 31, 22, 0, 0, 0, time.UTC)); got != "2025-12" {
		t.Errorf("PreviousPeriod must use East Africa Time: got %s, want 2025-12", got)
	}
}
