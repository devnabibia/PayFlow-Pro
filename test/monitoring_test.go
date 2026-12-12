package test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/example/payflow/internal/monitoring"
)

func (e *env) setMonitoring(merchant string, cfg map[string]any) {
	e.t.Helper()
	if c, b := e.adm("PATCH", "/admin/merchants/"+merchant, map[string]any{"monitoring_config": cfg}); c != 200 {
		e.t.Fatalf("set monitoring: %d %v", c, b)
	}
}

func (e *env) alerts(query string) []map[string]any {
	e.t.Helper()
	_, b := e.adm("GET", "/admin/alerts?"+query, nil)
	var out []map[string]any
	if arr, ok := b["data"].([]any); ok {
		for _, x := range arr {
			out = append(out, x.(map[string]any))
		}
	}
	return out
}

func TestMonitoring_FlagsButDoesNotBlockByDefault(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	// default: 5+ payments to one destination within 10 minutes is flagged, never blocked
	for i := 0; i < 6; i++ {
		e.mustCreate(key, fmt.Sprint("k", i), collection("mpesa", "254712349999", 100000))
	}
	if c := e.count(`SELECT count(*) FROM payments`); c != 6 {
		t.Fatalf("flag-only rules must not stop payments: %d created", c)
	}
	as := e.alerts("rule=velocity_destination")
	if len(as) == 0 || as[0]["action"] != "flagged" || as[0]["status"] != "open" {
		t.Fatalf("expected an open flagged velocity alert, got %v", as)
	}
	if len(as) != 1 {
		t.Errorf("a burst must be de-duplicated into one alert per window, got %d", len(as))
	}
	// customer-behaviour alerts are INTERNAL: the merchant must not see that they were flagged
	_, mb, _ := e.do("GET", "/v1/alerts", key, nil, nil)
	if strings.Contains(string(mb), "velocity") {
		t.Errorf("an internal alert leaked to the merchant: %s", mb)
	}
}

func TestMonitoring_BlockMode_RejectsGenericallyAndKeepsEvidence(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	e.setMonitoring("acme", map[string]any{"velocity_dest": 3, "velocity_dest_minutes": 10, "velocity_dest_action": "block"})

	for i := 0; i < 2; i++ {
		e.mustCreate(key, fmt.Sprint("ok", i), collection("mpesa", "254712349999", 100000))
	}
	code, b, h := e.do("POST", "/v1/payments", key, collection("mpesa", "254712349999", 100000), map[string]string{"Idempotency-Key": "blocked-1"})
	if code != 403 || !strings.Contains(string(b), "risk_blocked") {
		t.Fatalf("third payment: %d %s, want 403 risk_blocked", code, b)
	}
	if strings.Contains(string(b), "velocity") || strings.Contains(string(b), "destination") {
		t.Errorf("the rejection must not reveal which rule fired: %s", b)
	}
	if !strings.Contains(string(b), h.Get("X-Request-ID")) {
		t.Errorf("the rejection should quote the request id for support")
	}
	if c := e.count(`SELECT count(*) FROM payments`); c != 2 {
		t.Errorf("a blocked payment was created: %d payments", c)
	}
	if c := e.count(`SELECT count(*) FROM idempotency_keys WHERE key='blocked-1'`); c != 0 {
		t.Errorf("a blocked request consumed its idempotency key")
	}
	as := e.alerts("rule=velocity_destination")
	if len(as) != 1 || as[0]["action"] != "blocked" {
		t.Fatalf("evidence of the block missing: %v", as)
	}
	// a different destination is unaffected
	e.mustCreate(key, "other-dest", collection("mpesa", "254712348888", 100000))
	// after an operator relaxes the rule, the SAME key succeeds (it was never consumed)
	e.setMonitoring("acme", map[string]any{"velocity_dest": 50})
	if code, _, _ := e.do("POST", "/v1/payments", key, collection("mpesa", "254712349999", 100000), map[string]string{"Idempotency-Key": "blocked-1"}); code != 202 {
		t.Errorf("retry after relaxing the rule: %d, want 202", code)
	}
}

func TestMonitoring_AmountStructuringNewDestinationAndBurst(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")

	// amount over threshold: block mode
	e.setMonitoring("acme", map[string]any{"amount_over": 500_000, "amount_over_action": "block"})
	if code, _, _ := e.do("POST", "/v1/payments", key, collection("mpesa", "254712349999", 600_000), map[string]string{"Idempotency-Key": "big"}); code != 403 {
		t.Errorf("payment over the limit: %d, want 403", code)
	}
	e.mustCreate(key, "small", collection("mpesa", "254712349999", 400_000))

	// structuring: repeated amounts just under the threshold to one destination
	e.setMonitoring("acme", map[string]any{"amount_over": 1_000_000, "amount_over_action": "flag", "structuring_count": 3, "velocity_dest": 0})
	for i := 0; i < 3; i++ {
		e.mustCreate(key, fmt.Sprint("s", i), collection("mpesa", "254712347777", 950_000))
	}
	if as := e.alerts("rule=structuring"); len(as) != 1 || as[0]["severity"] != "high" {
		t.Errorf("structuring alert: %v", as)
	}

	// large payout to a never-paid destination is flagged; once paid successfully it is not flagged again
	e.setMonitoring("acme", map[string]any{"new_destination_payout": 200_000, "velocity_dest": 0, "amount_over": 0, "structuring_count": 0})
	f := e.mustCreate(key, "fund", collection("bank", "123456789999", 3_000_000))
	e.waitStatus(f, "succeeded")
	p1 := e.mustCreate(key, "po1", payout("123456789999", 300_000))
	e.waitStatus(p1, "succeeded")
	e.mustCreate(key, "po2", payout("123456789999", 300_000))
	if as := e.alerts("rule=new_destination_payout"); len(as) != 1 {
		t.Errorf("new-destination alerts = %d, want exactly 1 (the first payout)", len(as))
	}

	// request burst is operational, so the MERCHANT can see it
	e.setMonitoring("acme", map[string]any{"burst_per_minute": 3, "new_destination_payout": 0})
	for i := 0; i < 5; i++ {
		e.mustCreate(key, fmt.Sprint("b", i), collection("mpesa", fmt.Sprintf("2547123%05d", 10000+i), 100000))
	}
	_, mb, _ := e.do("GET", "/v1/alerts", key, nil, nil)
	if !strings.Contains(string(mb), "request_burst") {
		t.Errorf("operational alert not visible to the merchant: %s", mb)
	}
	if strings.Contains(string(mb), `"merchant_id"`) || strings.Contains(string(mb), `"visibility"`) {
		t.Errorf("internal fields leaked into the merchant view: %s", mb)
	}
}

func TestMonitoring_SweepRatiosAndAlertLifecycle(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	e.setMonitoring("acme", map[string]any{"velocity_dest": 0, "burst_per_minute": 0})

	// 25 declined collections => failure ratio alert
	for i := 0; i < 25; i++ {
		e.mustCreate(key, fmt.Sprint("f", i), collection("mpesa", fmt.Sprintf("2547%04d1111", i), 100000))
	}
	waitFor(t, 15e9, "declines settled", func() bool {
		return e.count(`SELECT count(*) FROM payments WHERE status='failed'`) == 25
	})
	ctx := context.Background()
	if n, err := monitoring.Sweep(ctx, e.db); err != nil || n != 1 {
		t.Fatalf("sweep created %d alerts (err %v), want 1 failure_ratio alert", n, err)
	}
	if n, _ := monitoring.Sweep(ctx, e.db); n != 0 {
		t.Errorf("a second sweep in the same hour created %d duplicate alerts", n)
	}
	as := e.alerts("rule=failure_ratio")
	if len(as) != 1 || as[0]["visibility"] != "merchant" {
		t.Fatalf("failure_ratio alert: %v", as)
	}
	_, mb, _ := e.do("GET", "/v1/alerts", key, nil, nil)
	if !strings.Contains(string(mb), "failure_ratio") {
		t.Errorf("merchant should see their own failure ratio alert")
	}

	// refunds above 30% of collections => refund_ratio
	a := e.mustCreate(key, "a", collection("mpesa", "254712349999", 2_000_000))
	b := e.mustCreate(key, "b", collection("mpesa", "254712348888", 2_000_000))
	e.waitStatus(a, "succeeded")
	e.waitStatus(b, "succeeded")
	_, r := e.refund(key, a, "r", map[string]any{"amount": 1_500_000})
	e.waitStatus(r["id"].(string), "succeeded")
	monitoring.Sweep(ctx, e.db)
	if len(e.alerts("rule=refund_ratio")) != 1 {
		t.Errorf("refund ratio alert missing")
	}

	// lifecycle: ack, then resolve (a note is required), then it is closed for good
	id := fmt.Sprint(int64(as[0]["id"].(float64)))
	if c, _ := e.adm("POST", "/admin/alerts/"+id+"/ack", map[string]any{"note": "looking"}); c != 200 {
		t.Errorf("ack: %d", c)
	}
	if c, _ := e.adm("POST", "/admin/alerts/"+id+"/resolve", map[string]any{}); c != 400 {
		t.Errorf("resolving without a note: %d, want 400", c)
	}
	if c, _ := e.adm("POST", "/admin/alerts/"+id+"/resolve", map[string]any{"note": "merchant had a bad deploy"}); c != 200 {
		t.Errorf("resolve: %d", c)
	}
	if c, _ := e.adm("POST", "/admin/alerts/"+id+"/resolve", map[string]any{"note": "again"}); c != 404 {
		t.Errorf("re-resolving: %d, want 404", c)
	}
	if open := e.alerts("status=open&rule=failure_ratio"); len(open) != 0 {
		t.Errorf("resolved alert still open")
	}
	_, al := e.adm("GET", "/admin/audit-log?merchant_id=acme", nil)
	if !strings.Contains(fmt.Sprint(al), "alert.resolved") {
		t.Errorf("alert handling is not audited")
	}
}

// A malformed per-merchant override must never stop payments.
func TestMonitoring_BrokenConfigDoesNotStopPayments(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	if _, err := e.db.Exec(`UPDATE merchants SET monitoring_config = '{"amount_over":"not-a-number"}' WHERE id='acme'`); err != nil {
		t.Fatal(err)
	}
	if id := e.mustCreate(key, "k", collection("mpesa", "254712349999", 100000)); id == "" {
		t.Fatal("no payment")
	}
}
