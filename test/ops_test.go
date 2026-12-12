package test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/example/payflow/internal/jobs"
)

func (e *env) listPage(key, query string) (ids []string, next string, code int) {
	e.t.Helper()
	code, b, _ := e.do("GET", "/v1/payments?"+query, key, nil, nil)
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		NextCursor string `json:"next_cursor"`
	}
	json.Unmarshal(b, &out)
	for _, d := range out.Data {
		ids = append(ids, d.ID)
	}
	return ids, out.NextCursor, code
}

func TestPagination_KeysetIsStableUnderInserts(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	var created []string
	for i := 0; i < 7; i++ {
		created = append(created, e.mustCreate(key, fmt.Sprint("k", i), collection("mpesa", "254712345555", 100000)))
	}
	page1, c1, _ := e.listPage(key, "limit=3")
	if len(page1) != 3 || c1 == "" {
		t.Fatalf("page 1 = %d items, cursor %q", len(page1), c1)
	}
	// A new payment arrives between page 1 and page 2: offset pagination would now repeat an item.
	newest := e.mustCreate(key, "late", collection("mpesa", "254712345555", 100000))
	page2, c2, _ := e.listPage(key, "limit=3&cursor="+c1)
	page3, c3, _ := e.listPage(key, "limit=3&cursor="+c2)
	if len(page2) != 3 || len(page3) != 1 || c3 != "" {
		t.Fatalf("pages = %d,%d items, final cursor %q", len(page2), len(page3), c3)
	}
	seen := map[string]bool{}
	for _, id := range append(append(page1, page2...), page3...) {
		if seen[id] {
			t.Errorf("payment %s returned twice across pages", id)
		}
		seen[id] = true
	}
	for _, id := range created {
		if !seen[id] {
			t.Errorf("payment %s skipped by pagination", id)
		}
	}
	if seen[newest] {
		t.Errorf("a payment created mid-pagination must not appear in later (older) pages")
	}
	// newest first
	if page1[0] != created[6] {
		t.Errorf("first item = %s, want the most recent payment", page1[0])
	}
	if _, _, code := e.listPage(key, "cursor=garbage"); code != 400 {
		t.Errorf("garbage cursor: %d, want 400", code)
	}
	// status filter composes with cursors
	e.waitStatus(created[6], "succeeded")
	ids, _, _ := e.listPage(key, "status=succeeded&limit=100")
	if len(ids) == 0 {
		t.Errorf("status filter returned nothing")
	}
}

func TestWalletStatement_RunningBalanceAddsUp(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	fund := e.mustCreate(key, "fund", collection("bank", "123456785555", 1_000_000))
	e.waitStatus(fund, "succeeded")
	p1 := e.mustCreate(key, "p1", payout("123456785555", 500_000))
	e.waitStatus(p1, "succeeded")
	p2 := e.mustCreate(key, "p2", payout("123456781111", 100_000)) // declined: hold then release
	e.waitStatus(p2, "failed")

	type entry struct {
		ID           int64   `json:"id"`
		Amount       int64   `json:"amount"`
		BalanceAfter int64   `json:"balance_after"`
		Type         string  `json:"type"`
		PaymentID    *string `json:"payment_id"`
	}
	fetch := func(q string) (es []entry, next string) {
		code, b, _ := e.do("GET", "/v1/wallet/entries?"+q, key, nil, nil)
		if code != 200 {
			t.Fatalf("statement: %d %s", code, b)
		}
		var out struct {
			Data       []entry `json:"data"`
			NextCursor string  `json:"next_cursor"`
		}
		json.Unmarshal(b, &out)
		return out.Data, out.NextCursor
	}
	all, next := fetch("limit=100")
	if next != "" || len(all) != 4 {
		t.Fatalf("entries = %d (next=%q), want 4: fund settle, hold, hold, hold-release", len(all), next)
	}
	var sum int64
	types := map[string]int{}
	for _, en := range all {
		sum += en.Amount
		types[en.Type]++
		if en.PaymentID == nil {
			t.Errorf("entry %d has no payment_id", en.ID)
		}
	}
	bal := e.balance(key)
	if sum != bal || all[0].BalanceAfter != bal {
		t.Errorf("sum of entries=%d, newest balance_after=%d, actual balance=%d; all three must agree", sum, all[0].BalanceAfter, bal)
	}
	if all[len(all)-1].BalanceAfter != all[len(all)-1].Amount {
		t.Errorf("the oldest entry's running balance must equal its own amount")
	}
	if types["settle"] != 1 || types["hold"] != 2 || types["hold-release"] != 1 {
		t.Errorf("entry types = %v", types)
	}
	// pages concatenate to the same list
	var paged []entry
	cur := ""
	for i := 0; i < 5; i++ {
		es, n := fetch("limit=2&cursor=" + cur)
		paged = append(paged, es...)
		if cur = n; cur == "" {
			break
		}
	}
	if len(paged) != len(all) {
		t.Fatalf("paged %d entries, want %d", len(paged), len(all))
	}
	for i := range all {
		if paged[i].ID != all[i].ID {
			t.Errorf("page order differs at %d", i)
		}
	}
	// another merchant sees none of it
	other := e.merchant("globex")
	_, b, _ := e.do("GET", "/v1/wallet/entries", other, nil, nil)
	if strings.Contains(string(b), fund) {
		t.Errorf("statement leaked across merchants")
	}
}

func TestJobs_InvariantAuditDetectsTampering(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	id := e.mustCreate(key, "k1", collection("mpesa", "254712345555", 100000))
	e.waitStatus(id, "succeeded")
	ctx := context.Background()
	if v := jobs.CheckInvariants(ctx, e.db, quietLogger()); len(v) != 0 {
		t.Fatalf("healthy ledger reported violations: %v", v)
	}
	// Someone edits a cached balance behind the application's back (the accounts table is
	// not append-only; only entries are). The audit must notice.
	if _, err := e.db.Exec(`UPDATE accounts SET balance = balance + 1 WHERE code = 'revenue:fees:KES'`); err != nil {
		t.Fatal(err)
	}
	v := jobs.CheckInvariants(ctx, e.db, quietLogger())
	if len(v) == 0 || !strings.Contains(v[0], "revenue:fees:KES") {
		t.Fatalf("tampering not detected: %v", v)
	}
	_, b, _ := e.do("GET", "/metrics", e.admin, nil, nil)
	if !strings.Contains(string(b), "payflow_ledger_invariants_ok 0") {
		t.Errorf("gauge should read 0 after a violation")
	}
}

func TestJobs_RetentionPrunesOnlyWhatIsSafe(t *testing.T) {
	e := newEnv(t)
	e.merchant("acme")
	exec := func(q string, a ...any) {
		if _, err := e.db.Exec(q, a...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO webhook_endpoints (id, merchant_id, url, secret) VALUES ('00000000-0000-0000-0000-0000000000e1','acme','http://x','s')`)
	ev := func(id, age string) {
		exec(`INSERT INTO webhook_events (id, merchant_id, type, payload, created_at) VALUES ($1,'acme','t','{}', now() - $2::interval)`, id, age)
	}
	del := func(evID, status, age string) {
		exec(`INSERT INTO webhook_deliveries (event_id, endpoint_id, status, created_at, delivered_at)
		      VALUES ($1,'00000000-0000-0000-0000-0000000000e1',$2, now() - $3::interval, CASE WHEN $2='delivered' THEN now() - $3::interval END)`, evID, status, age)
	}
	ev("00000000-0000-0000-0000-000000000001", "40 days") // old + delivered  -> pruned (delivery AND event)
	del("00000000-0000-0000-0000-000000000001", "delivered", "40 days")
	ev("00000000-0000-0000-0000-000000000002", "40 days") // old but DEAD (needs a human) -> kept
	del("00000000-0000-0000-0000-000000000002", "dead", "40 days")
	ev("00000000-0000-0000-0000-000000000003", "1 day") // recent delivered -> kept
	del("00000000-0000-0000-0000-000000000003", "delivered", "1 day")
	ev("00000000-0000-0000-0000-000000000004", "40 days") // old but still pending -> kept
	del("00000000-0000-0000-0000-000000000004", "pending", "40 days")
	cb := func(age string, processed bool) {
		exec(`INSERT INTO provider_callbacks (provider, provider_ref, status, raw, received_at, processed_at)
		      VALUES ('mpesa','r','succeeded','{}', now() - $1::interval, CASE WHEN $2 THEN now() END)`, age, processed)
	}
	cb("100 days", true)  // pruned
	cb("100 days", false) // unprocessed: evidence of a problem -> kept
	cb("2 days", true)    // recent -> kept

	n, err := jobs.ApplyRetention(context.Background(), e.db, jobs.DefaultRetention())
	if err != nil {
		t.Fatal(err)
	}
	if n.Deliveries != 1 || n.Events != 1 || n.Callbacks != 1 {
		t.Errorf("pruned %+v, want exactly 1 delivery, 1 event, 1 callback", n)
	}
	if c := e.count(`SELECT count(*) FROM webhook_deliveries`); c != 3 {
		t.Errorf("deliveries left = %d, want 3 (dead, recent, pending)", c)
	}
	if c := e.count(`SELECT count(*) FROM provider_callbacks`); c != 2 {
		t.Errorf("callbacks left = %d, want 2", c)
	}
}

func TestJobs_ScheduledReconciliation(t *testing.T) {
	e, _ := darajaEnv(t) // real Daraja adapter: it has NO statement API
	key := e.merchant("acme")
	id := e.mustCreate(key, "k1", collection("mpesa", "254712345555", 100000))
	e.waitStatus(id, "succeeded")
	cfg := jobs.Config{DB: e.db, Recon: e.recon, Providers: e.provs, Log: quietLogger(), ReconGrace: time.Millisecond}

	// No statement uploaded: reconciling against nothing would flag every settled payment.
	time.Sleep(20 * time.Millisecond)
	jobs.ReconcileAll(context.Background(), cfg)
	if c := e.count(`SELECT count(*) FROM recon_runs WHERE provider='mpesa'`); c != 0 {
		t.Errorf("reconciled mpesa without any statement (%d runs): that manufactures false discrepancies", c)
	}
	if c := e.count(`SELECT count(*) FROM discrepancies`); c != 0 {
		t.Errorf("false discrepancies created: %d", c)
	}

	// Once a statement exists for the window, the same job runs and finds the real gap.
	code, b, _ := e.do("POST", "/admin/reconciliation/statements/mpesa", e.admin, map[string]any{
		"batch": "b1", "lines": []map[string]any{{"ref": "ws_CO_OTHER", "receipt": "R", "amount": 5000, "currency": "KES", "occurred_at": time.Now().UTC().Format(time.RFC3339)}}}, nil)
	if code != 200 {
		t.Fatalf("ingest: %d %s", code, b)
	}
	jobs.ReconcileAll(context.Background(), cfg)
	if c := e.count(`SELECT count(*) FROM recon_runs WHERE provider='mpesa'`); c != 1 {
		t.Errorf("recon runs = %d, want 1", c)
	}
	if c := e.count(`SELECT count(*) FROM discrepancies WHERE kind='missing_in_ledger' AND subject='ws_CO_OTHER'`); c != 1 {
		t.Errorf("expected the unknown statement line to be flagged")
	}
}

func TestJobs_RunLoopExecutesOnSchedule(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	e.waitStatus(e.mustCreate(key, "k1", collection("bank", "123456785555", 100000)), "succeeded")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		jobs.Run(ctx, jobs.Config{DB: e.db, Recon: e.recon, Providers: e.provs, Log: quietLogger(),
			InvariantsEvery: 50 * time.Millisecond, ReconEvery: 100 * time.Millisecond, ReconGrace: time.Millisecond})
	}()
	waitFor(t, 5*time.Second, "scheduled reconciliation of the bank", func() bool {
		return e.count(`SELECT count(*) FROM recon_runs WHERE provider='bank'`) >= 2
	})
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Error("jobs.Run did not stop on context cancellation")
	}
	if c := e.count(`SELECT count(*) FROM discrepancies WHERE provider='bank'`); c != 0 {
		t.Errorf("a clean provider produced %d discrepancies", c)
	}
}
