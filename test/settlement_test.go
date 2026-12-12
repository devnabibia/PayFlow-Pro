package test

import (
	"context"
	"encoding/csv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/example/payflow/internal/jobs"
	"github.com/example/payflow/internal/reports"
)

func eatDay(offset int) string {
	return time.Now().In(reports.Location).AddDate(0, 0, offset).Format("2006-01-02")
}

func (e *env) configureSettlement(merchant, dest string, min int64) {
	e.t.Helper()
	if c, b := e.adm("PATCH", "/admin/merchants/"+merchant, map[string]any{"settlement_provider": "bank", "settlement_destination": dest,
		"settlement_schedule": "daily", "settlement_min_amount": min}); c != 200 {
		e.t.Fatalf("configure settlement: %d %v", c, b)
	}
}

func (e *env) runSettlement(merchant, date string) (created bool, paymentID string) {
	e.t.Helper()
	c, b := e.adm("POST", "/admin/settlements/run?merchant_id="+merchant+"&date="+date, nil)
	if c != 200 {
		e.t.Fatalf("run settlement: %d %v", c, b)
	}
	created, _ = b["created"].(bool)
	if p, ok := b["payment"].(map[string]any); ok {
		paymentID, _ = p["id"].(string)
	}
	return
}

func TestSettlement_SweepsBalanceOncePerDay_WithSafetyLimits(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	e.configureSettlement("acme", "123456789999", 50_000)
	for i, amt := range []int64{1_000_000, 500_000, 250_000} {
		e.waitStatus(e.mustCreate(key, string(rune('a'+i)), collection("bank", "123456788888", amt)), "succeeded")
	}
	if got := e.balance(key); got != 1_723_750 { // 985,000 + 492,500 + 246,250
		t.Fatalf("balance = %d, want 1723750", got)
	}

	created, pid := e.runSettlement("acme", eatDay(0))
	if !created {
		t.Fatal("no settlement created")
	}
	e.waitStatus(pid, "succeeded")
	var amount int64
	var origin, dest string
	e.db.QueryRow(`SELECT amount, origin, destination FROM payments WHERE id=$1`, pid).Scan(&amount, &origin, &dest)
	if amount != 1_723_700 || origin != "settlement" || dest != "123456789999" {
		t.Errorf("settlement payout = %d to %s (%s), want 1723700 to the configured account", amount, dest, origin)
	}
	if got := e.balance(key); got != 50 {
		t.Errorf("balance after settling = %d, want the 50 minor-unit remainder that is not payable", got)
	}

	// idempotent per day, whoever asks and however often
	if again, _ := e.runSettlement("acme", eatDay(0)); again {
		t.Errorf("a second settlement was created for the same day")
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); e.adm("POST", "/admin/settlements/run?merchant_id=acme&date="+eatDay(0), nil) }()
	}
	wg.Wait()
	if c := e.count(`SELECT count(*) FROM settlements`); c != 1 {
		t.Errorf("settlements = %d after concurrent runs, want 1", c)
	}

	// below the minimum: nothing to do
	if c, _ := e.runSettlement("acme", eatDay(1)); c {
		t.Errorf("settled a balance below the minimum")
	}
	// funds arrive; the next day sweeps them
	e.waitStatus(e.mustCreate(key, "d", collection("bank", "123456788888", 2_000_000)), "succeeded")
	if c, _ := e.runSettlement("acme", eatDay(1)); !c {
		t.Errorf("next day's settlement not created")
	}

	// a declined settlement releases the funds and may be retried the same day
	e.waitStatus(e.mustCreate(key, "e", collection("bank", "123456788888", 2_000_000)), "succeeded")
	before := e.balance(key)
	e.sims["bank"].ForceFailPayouts(1)
	_, failed := e.runSettlement("acme", eatDay(2))
	e.waitStatus(failed, "failed")
	if got := e.balance(key); got != before {
		t.Errorf("balance after a failed settlement = %d, want %d (released)", got, before)
	}
	c, retry := e.runSettlement("acme", eatDay(2))
	if !c {
		t.Fatal("a failed settlement must be retryable the same day")
	}
	e.waitStatus(retry, "succeeded")

	// but not forever: after 3 failures in a day it stops and waits for a human
	e.waitStatus(e.mustCreate(key, "f", collection("bank", "123456788888", 2_000_000)), "succeeded")
	e.sims["bank"].ForceFailPayouts(10)
	for i := 0; i < 3; i++ {
		_, p := e.runSettlement("acme", eatDay(3))
		e.waitStatus(p, "failed")
	}
	if c, _ := e.runSettlement("acme", eatDay(3)); c {
		t.Errorf("settlement kept retrying after 3 failures in a day")
	}

	// merchants see their settlements with the payout status
	_, sb, _ := e.do("GET", "/v1/settlements", key, nil, nil)
	if !strings.Contains(string(sb), `"status":"succeeded"`) || !strings.Contains(string(sb), `"period_date":"`+eatDay(0)+`"`) {
		t.Errorf("settlement list: %s", sb)
	}
	e.assertLedgerHealthy()
}

func TestSettlement_NeverForActiveOnly_ManualAndUnconfigured(t *testing.T) {
	e := newEnv(t)
	k1 := e.merchant("daily-co")
	k2 := e.merchant("manual-co")
	e.merchant("none-co")
	e.configureSettlement("daily-co", "123456789999", 0)
	e.adm("PATCH", "/admin/merchants/manual-co", map[string]any{"settlement_provider": "bank", "settlement_destination": "123456789999", "settlement_schedule": "manual"})
	e.waitStatus(e.mustCreate(k1, "a", collection("bank", "123456788888", 1_000_000)), "succeeded")
	e.waitStatus(e.mustCreate(k2, "a", collection("bank", "123456788888", 1_000_000)), "succeeded")

	_, b := e.adm("POST", "/admin/settlements/run?date="+eatDay(0), nil)
	if b["created"] != float64(1) {
		t.Errorf("run-all created %v settlements, want 1 (only the daily merchant)", b["created"])
	}
	if c, _ := e.runSettlement("none-co", eatDay(0)); c {
		t.Errorf("settled a merchant with no destination")
	}
	// a suspended merchant is never paid out automatically
	e.adm("PATCH", "/admin/merchants/daily-co", map[string]any{"status": "suspended"})
	e.waitStatus(e.mustCreate(k2, "b", collection("bank", "123456788888", 1_000_000)), "succeeded")
	if c, _ := e.runSettlement("daily-co", eatDay(1)); c {
		t.Errorf("settled a suspended merchant")
	}
}

func TestJobs_PlatformLoopsRunOnTheirOwn(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	e.configureSettlement("acme", "123456789999", 0)
	e.waitStatus(e.mustCreate(key, "a", collection("bank", "123456788888", 1_000_000)), "succeeded")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		jobs.Run(ctx, jobs.Config{DB: e.db, Recon: e.recon, Payments: e.svc, Providers: e.provs, Log: quietLogger(), Currency: "KES",
			SettlementEvery: 50 * time.Millisecond, MonitoringEvery: 50 * time.Millisecond, BillingEvery: 50 * time.Millisecond})
	}()
	waitFor(t, 8*time.Second, "automatic settlement", func() bool {
		return e.count(`SELECT count(*) FROM payments WHERE origin='settlement' AND status='succeeded'`) == 1
	})
	time.Sleep(300 * time.Millisecond) // many more ticks: it must still be exactly one
	cancel()
	<-done
	if c := e.count(`SELECT count(*) FROM settlements`); c != 1 {
		t.Errorf("the scheduler created %d settlements for one day, want 1", c)
	}
}

func TestReports_SettlementStatementReconcilesToTheLedger(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	other := e.merchant("globex")
	e.waitStatus(e.mustCreate(other, "o", collection("mpesa", "254712349999", 777_000)), "succeeded")

	a := e.mustCreate(key, "a", collection("mpesa", "254712349999", 1_000_000)) // fee 15,000
	b := e.mustCreate(key, "b", collection("bank", "123456789999", 500_000))    // fee 7,500
	c := e.mustCreate(key, "c", collection("mpesa", "254712348888", 100_000))   // fee 1,500 -> will be voided
	for _, id := range []string{a, b, c} {
		e.waitStatus(id, "succeeded")
	}
	_, r := e.refund(key, a, "r", map[string]any{"amount": 200_000})
	e.waitStatus(r["id"].(string), "succeeded")
	p1 := e.mustCreate(key, "p1", payout("123456789999", 300_000))
	e.waitStatus(p1, "succeeded")
	p2 := e.mustCreate(key, "p2", payout("123456781111", 100_000)) // declined: hold then release
	e.waitStatus(p2, "failed")
	if code, _ := e.adm("POST", "/admin/payments/"+c+"/void", map[string]any{"reason": "test void"}); code != 200 {
		t.Fatalf("void: %d", code)
	}

	_, rb, _ := e.do("GET", "/v1/reports/settlement", key, nil, nil)
	rep := jm(rb)
	col := rep["collections"].(map[string]any)
	if col["count"] != float64(3) || col["gross"] != float64(1_600_000) || col["fees"] != float64(24_000) || col["net"] != float64(1_576_000) {
		t.Errorf("collections = %v", col)
	}
	ref := rep["refunds"].(map[string]any)
	pay := rep["payouts"].(map[string]any)
	if ref["count"] != float64(1) || ref["gross"] != float64(200_000) {
		t.Errorf("refunds = %v", ref)
	}
	if pay["count"] != float64(1) || pay["gross"] != float64(300_000) { // the declined payout and its release cancel out
		t.Errorf("payouts = %v, want only the successful 300,000 (hold and release of the failed one net to zero)", pay)
	}
	if rep["adjustments"] != float64(-98_500) {
		t.Errorf("adjustments = %v, want -98500 (the voided collection's net)", rep["adjustments"])
	}
	want := float64(1_576_000 - 200_000 - 300_000 - 98_500)
	if rep["closing_balance"] != want || rep["opening_balance"] != float64(0) {
		t.Errorf("opening/closing = %v/%v, want 0/%v", rep["opening_balance"], rep["closing_balance"], want)
	}
	if rep["reconciles"] != true || rep["unclassified"] != float64(0) {
		t.Errorf("the statement does not reconcile to the ledger: %v", rep)
	}
	if got := e.balance(key); float64(got) != rep["closing_balance"] {
		t.Errorf("closing balance %v != live balance %d", rep["closing_balance"], got)
	}
	bp := rep["by_provider"].([]any)
	var g float64
	for _, x := range bp {
		g += x.(map[string]any)["gross"].(float64)
	}
	if len(bp) != 2 || g != 1_600_000 {
		t.Errorf("by_provider = %v", bp)
	}
	if days := rep["by_day"].([]any); len(days) != 1 {
		t.Errorf("by_day = %v, want a single day", days)
	}
	if strings.Contains(string(rb), "777000") {
		t.Errorf("another merchant's activity is in this statement")
	}

	// a past window with no activity still reconciles: opening == closing == today's balance
	y := eatDay(-3)
	_, pb, _ := e.do("GET", "/v1/reports/settlement?from="+y+"&to="+y, key, nil, nil)
	past := jm(pb)
	if past["opening_balance"] != float64(0) || past["closing_balance"] != float64(0) || past["reconciles"] != true {
		t.Errorf("empty past window: %v", past)
	}
	for _, q := range []string{"from=bad", "from=2026-12-05&to=2026-12-01", "from=2020-01-01&to=2026-01-01"} {
		if c, _, _ := e.do("GET", "/v1/reports/settlement?"+q, key, nil, nil); c != 400 {
			t.Errorf("?%s: %d, want 400", q, c)
		}
	}
}

func TestReports_CSVExportIsMaskedAndInjectionSafe(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	evil := collection("mpesa", "254712349999", 150_000)
	evil["reference"] = `=HYPERLINK("http://evil.example","pay")`
	id := e.mustCreate(key, "k", evil)
	e.waitStatus(id, "succeeded")
	e.waitStatus(e.mustCreate(key, "p", payout("123456789999", 100_000)), "succeeded")

	code, body, h := e.do("GET", "/v1/reports/transactions.csv", key, nil, nil)
	if code != 200 || !strings.HasPrefix(h.Get("Content-Type"), "text/csv") || !strings.Contains(h.Get("Content-Disposition"), "attachment") {
		t.Fatalf("csv: %d %s %s", code, h.Get("Content-Type"), h.Get("Content-Disposition"))
	}
	rows, err := csv.NewReader(strings.NewReader(string(body))).ReadAll()
	if err != nil || len(rows) != 3 {
		t.Fatalf("csv rows = %d (err %v), want header + 2", len(rows), err)
	}
	idx := map[string]int{}
	for i, name := range rows[0] {
		idx[name] = i
	}
	for _, r := range rows[1:] {
		if strings.Contains(r[idx["destination"]], "254712349999") || strings.Contains(r[idx["destination"]], "123456789999") {
			t.Errorf("full destination in export: %s", r[idx["destination"]])
		}
		switch r[idx["kind"]] {
		case "collection":
			if !strings.HasPrefix(r[idx["reference"]], "'=") {
				t.Errorf("formula not neutralised, a spreadsheet would execute it: %q", r[idx["reference"]])
			}
			if r[idx["net_to_wallet"]] != "147750" {
				t.Errorf("collection net = %s", r[idx["net_to_wallet"]])
			}
		case "payout":
			if r[idx["net_to_wallet"]] != "-100000" {
				t.Errorf("payout net = %s, want -100000", r[idx["net_to_wallet"]])
			}
		}
	}
}

func TestReports_PlatformSummaryMatchesTheBooks(t *testing.T) {
	e := newEnv(t)
	k1, k2 := e.merchant("acme"), e.merchant("globex")
	e.waitStatus(e.mustCreate(k1, "a", collection("mpesa", "254712349999", 1_000_000)), "succeeded")
	e.waitStatus(e.mustCreate(k2, "b", collection("bank", "123456789999", 2_000_000)), "succeeded")
	e.waitStatus(e.mustCreate(k2, "c", payout("123456789999", 500_000)), "succeeded")

	_, b := e.adm("GET", "/admin/reports/platform", nil)
	if b["fee_revenue"] != float64(45_000) { // 15,000 + 30,000
		t.Errorf("fee_revenue = %v, want 45000", b["fee_revenue"])
	}
	var wallets int64
	e.db.QueryRow(`SELECT COALESCE(-SUM(balance),0) FROM accounts WHERE code LIKE 'merchant:%:wallet:%'`).Scan(&wallets)
	if b["total_merchant_balances"] != float64(wallets) {
		t.Errorf("total_merchant_balances = %v, want %d", b["total_merchant_balances"], wallets)
	}
	pos := b["provider_positions"].(map[string]any)
	if _, ok := pos["mpesa"]; !ok {
		t.Errorf("no mpesa position: %v", pos)
	}
	if ms := b["merchants"].([]any); len(ms) != 2 {
		t.Errorf("merchants = %d", len(ms))
	}
	if c, _, _ := e.do("GET", "/admin/reports/platform", e.merchant("x1"), nil, nil); c != 401 {
		t.Errorf("a merchant key reached the platform report: %d", c)
	}
}
