package test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func jm(b []byte) map[string]any {
	var m map[string]any
	json.Unmarshal(b, &m)
	return m
}

func (e *env) adm(method, path string, body any) (int, map[string]any) {
	e.t.Helper()
	code, b, _ := e.do(method, path, e.admin, body, nil)
	return code, jm(b)
}

func TestKeys_ScopesRevocationAndLockoutProtection(t *testing.T) {
	e := newEnv(t)
	full := e.merchant("acme")
	other := e.merchant("globex")

	code, b, _ := e.do("POST", "/v1/api-keys", full, map[string]any{"name": "dashboard", "scope": "read"}, nil)
	if code != 201 {
		t.Fatalf("create read key: %d %s", code, b)
	}
	rk := jm(b)
	readKey := rk["api_key"].(string)
	if !strings.HasPrefix(readKey, "pf_") || rk["key_prefix"] != readKey[:9] {
		t.Errorf("bad key/prefix: %v", rk)
	}

	// a read-only key reads but cannot write
	if code, _, _ := e.do("GET", "/v1/payments", readKey, nil, nil); code != 200 {
		t.Errorf("read key GET: %d", code)
	}
	if code, b, _ := e.do("POST", "/v1/payments", readKey, collection("mpesa", "254712349999", 100000), map[string]string{"Idempotency-Key": "x"}); code != 403 || !strings.Contains(string(b), "read_only_key") {
		t.Errorf("read key POST: %d %s, want 403 read_only_key", code, b)
	}
	if code, _, _ := e.do("POST", "/v1/api-keys", readKey, map[string]any{"name": "escalate"}, nil); code != 403 {
		t.Errorf("a read key must not be able to mint keys: %d", code)
	}

	// listing never reveals a key, only its prefix
	_, lb, _ := e.do("GET", "/v1/api-keys", full, nil, nil)
	if strings.Contains(string(lb), readKey) || strings.Contains(string(lb), "api_key") {
		t.Errorf("key list leaks secrets: %s", lb)
	}
	var list struct{ Data []map[string]any }
	json.Unmarshal(lb, &list)
	var defaultID, readID string
	for _, k := range list.Data {
		if k["name"] == "default" {
			defaultID = k["id"].(string)
		}
		if k["name"] == "dashboard" {
			readID = k["id"].(string)
		}
	}
	waitFor(t, 3*time.Second, "last_used_at recorded", func() bool {
		_, lb, _ := e.do("GET", "/v1/api-keys", full, nil, nil)
		return strings.Contains(string(lb), `"last_used_at":"`)
	})

	// another merchant cannot touch it
	if code, _, _ := e.do("DELETE", "/v1/api-keys/"+readID, other, nil, nil); code != 404 {
		t.Errorf("cross-merchant revoke: %d, want 404", code)
	}
	// revocation is immediate
	if code, _, _ := e.do("DELETE", "/v1/api-keys/"+readID, full, nil, nil); code != 200 {
		t.Fatalf("revoke: %d", code)
	}
	if code, _, _ := e.do("GET", "/v1/payments", readKey, nil, nil); code != 401 {
		t.Errorf("revoked key still works: %d", code)
	}

	// the last full-access key cannot be revoked (that would lock the merchant out)
	if code, b, _ := e.do("DELETE", "/v1/api-keys/"+defaultID, full, nil, nil); code != 409 || !strings.Contains(string(b), "last_full_key") {
		t.Errorf("revoking the last full key: %d %s, want 409", code, b)
	}
	_, nb, _ := e.do("POST", "/v1/api-keys", full, map[string]any{"name": "rotated"}, nil)
	second := jm(nb)["api_key"].(string)
	if code, _, _ := e.do("DELETE", "/v1/api-keys/"+defaultID, second, nil, nil); code != 200 {
		t.Errorf("revoking the old key after rotating: %d", code)
	}
	if code, _, _ := e.do("GET", "/v1/payments", full, nil, nil); code != 401 {
		t.Errorf("rotated-out key still works: %d", code)
	}
	if code, _, _ := e.do("GET", "/v1/payments", second, nil, nil); code != 200 {
		t.Errorf("new key rejected: %d", code)
	}
	if code, _, _ := e.do("POST", "/v1/api-keys", second, map[string]any{"scope": "admin"}, nil); code != 400 {
		t.Errorf("unknown scope: %d, want 400", code)
	}
}

func TestMerchantLifecycle_KYCSuspensionClosure_AndAudit(t *testing.T) {
	e := newEnv(t)
	code, b, _ := e.do("POST", "/admin/merchants", e.admin, map[string]any{"id": "kyc-shop", "name": "KYC Shop", "status": "pending_kyc"}, nil)
	if code != 201 {
		t.Fatalf("create: %d %s", code, b)
	}
	key := jm(b)["api_key"].(string)
	pay := func(idem string) (int, []byte) {
		c, b, _ := e.do("POST", "/v1/payments", key, collection("mpesa", "254712349999", 100000), map[string]string{"Idempotency-Key": idem})
		return c, b
	}

	// onboarding: can read and configure, but cannot move money until approved
	if c, b := pay("p1"); c != 403 || !strings.Contains(string(b), "merchant_not_active") {
		t.Errorf("pending_kyc payment: %d %s, want 403 merchant_not_active", c, b)
	}
	if c, _, _ := e.do("GET", "/v1/merchant", key, nil, nil); c != 200 {
		t.Errorf("pending merchant cannot read its profile: %d", c)
	}
	if c, _ := e.adm("PATCH", "/admin/merchants/kyc-shop", map[string]any{"status": "active", "kyc_note": "documents verified"}); c != 200 {
		t.Fatalf("approve: %d", c)
	}
	// the key was not consumed by the refused attempt, so the same key now works
	if c, b := pay("p1"); c != 202 {
		t.Errorf("after approval: %d %s", c, b)
	}

	e.adm("PATCH", "/admin/merchants/kyc-shop", map[string]any{"status": "suspended"})
	if c, _ := pay("p2"); c != 403 {
		t.Errorf("suspended merchant can still create payments: %d", c)
	}
	var pid string
	e.db.QueryRow(`SELECT id FROM payments LIMIT 1`).Scan(&pid)
	if c, _, _ := e.do("POST", "/v1/payments/"+pid+"/refunds", key, nil, map[string]string{"Idempotency-Key": "r"}); c != 403 {
		t.Errorf("suspended merchant can still refund: %d", c)
	}
	if c, _, _ := e.do("GET", "/v1/payments", key, nil, nil); c != 200 {
		t.Errorf("suspended merchant must still be able to read its data: %d", c)
	}
	e.adm("PATCH", "/admin/merchants/kyc-shop", map[string]any{"status": "closed"})
	if c, b, _ := e.do("GET", "/v1/payments", key, nil, nil); c != 403 || !strings.Contains(string(b), "merchant_closed") {
		t.Errorf("closed merchant: %d %s", c, b)
	}

	// the merchant's own key can never reach the admin API
	if c, _, _ := e.do("GET", "/admin/merchants", key, nil, nil); c != 401 {
		t.Errorf("merchant key on admin API: %d, want 401", c)
	}
	if c, _ := e.adm("PATCH", "/admin/merchants/kyc-shop", map[string]any{"status": "bogus"}); c != 400 {
		t.Errorf("bad status: %d", c)
	}
	if c, _ := e.adm("PATCH", "/admin/merchants/nobody", map[string]any{"status": "active"}); c != 404 {
		t.Errorf("unknown merchant: %d", c)
	}

	// every privileged action is in the audit log, which cannot be edited
	_, al := e.adm("GET", "/admin/audit-log?merchant_id=kyc-shop", nil)
	actions := fmt.Sprint(al["data"])
	for _, want := range []string{"merchant.created", "merchant.updated"} {
		if !strings.Contains(actions, want) {
			t.Errorf("audit log lacks %s: %s", want, actions)
		}
	}
	if _, err := e.db.Exec(`UPDATE audit_log SET action='x'`); err == nil {
		t.Error("audit log must be immutable")
	}
	if _, err := e.db.Exec(`DELETE FROM audit_log`); err == nil {
		t.Error("audit log must not allow deletes")
	}
}

func TestPlans_FeesQuotedAppliedSnapshottedAndReleased(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")

	bad := map[string]any{"name": "Bad", "rules": []map[string]any{{"provider": "*", "kind": "collection", "bps": 20000}}}
	if c, _ := e.adm("PUT", "/admin/plans/bad", bad); c != 400 {
		t.Errorf("a plan charging more than 100%%: %d, want 400", c)
	}
	pro := map[string]any{"name": "Pro", "description": "volume pricing", "monthly_fee": 0, "active": true, "rules": []map[string]any{
		{"provider": "mpesa", "kind": "collection", "fixed": 1000, "bps": 100, "min": 2000, "max": 50000},
		{"provider": "*", "kind": "collection", "bps": 50},
		{"provider": "*", "kind": "payout", "fixed": 5000},
	}}
	if c, b := e.adm("PUT", "/admin/plans/pro", pro); c != 200 {
		t.Fatalf("save plan: %d %v", c, b)
	}
	if c, _ := e.adm("PATCH", "/admin/merchants/acme", map[string]any{"plan_id": "does-not-exist"}); c != 400 {
		t.Errorf("unknown plan: %d, want 400", c)
	}
	if c, _ := e.adm("PATCH", "/admin/merchants/acme", map[string]any{"plan_id": "pro"}); c != 200 {
		t.Fatal("assign plan")
	}

	// the quote endpoint predicts exactly what will be charged
	_, qb, _ := e.do("GET", "/v1/fees/quote?provider=mpesa&amount=1000000", key, nil, nil)
	q := jm(qb)
	if q["fee"] != float64(11000) || q["merchant_net"] != float64(989000) { // 1000 + 1% of 1,000,000
		t.Errorf("quote = %v, want fee 11000 / net 989000", q)
	}
	if c, _, _ := e.do("GET", "/v1/fees/quote?provider=mpesa&amount=-5", key, nil, nil); c != 400 {
		t.Errorf("bad quote request: %d", c)
	}

	m := e.mustCreate(key, "m", collection("mpesa", "254712349999", 1_000_000))
	bk := e.mustCreate(key, "b", collection("bank", "123456789999", 1_000_000))
	e.waitStatus(m, "succeeded")
	e.waitStatus(bk, "succeeded")
	fee := func(id string) (f int64, plan string) {
		e.db.QueryRow(`SELECT fee, plan_id FROM payments WHERE id=$1`, id).Scan(&f, &plan)
		return
	}
	if f, pl := fee(m); f != 11000 || pl != "pro" {
		t.Errorf("mpesa fee/plan = %d/%s, want 11000/pro (matches the quote)", f, pl)
	}
	if f, _ := fee(bk); f != 5000 { // wildcard 0.5%
		t.Errorf("bank fee = %d, want 5000 (provider-specific rule beats the wildcard only where defined)", f)
	}
	if got := e.balance(key); got != 989_000+995_000 {
		t.Errorf("wallet = %d, want %d", got, 989_000+995_000)
	}

	// payout fee: held with the payout, returned if the payout fails
	before := e.balance(key)
	p1 := e.mustCreate(key, "p1", payout("123456789999", 500_000))
	if got := e.balance(key); got != before-505_000 {
		t.Errorf("wallet after payout request = %d, want %d (amount + 5,000 fee reserved)", got, before-505_000)
	}
	e.waitStatus(p1, "succeeded")
	mid := e.balance(key)
	p2 := e.mustCreate(key, "p2", payout("123456781111", 300_000)) // declined by the bank
	e.waitStatus(p2, "failed")
	if got := e.balance(key); got != mid {
		t.Errorf("wallet after a failed payout = %d, want %d (amount AND fee returned)", got, mid)
	}
	// a wallet that covers the amount but not the fee is refused
	code, b, _ := e.do("POST", "/v1/payments", key, payout("123456789999", mid-2000), map[string]string{"Idempotency-Key": "tight"})
	if code != 422 || !strings.Contains(string(b), "insufficient_funds") {
		t.Errorf("payout that cannot cover its own fee: %d %s, want 422", code, b)
	}

	// changing plans affects only NEW payments; history keeps the price it was charged
	e.adm("PATCH", "/admin/merchants/acme", map[string]any{"plan_id": "standard"})
	m2 := e.mustCreate(key, "m2", collection("mpesa", "254712348888", 1_000_000))
	e.waitStatus(m2, "succeeded")
	if f, pl := fee(m2); f != 15000 || pl != "standard" {
		t.Errorf("after the plan change fee/plan = %d/%s, want 15000/standard", f, pl)
	}
	if f, pl := fee(m); f != 11000 || pl != "pro" {
		t.Errorf("history rewritten: %d/%s", f, pl)
	}

	// platform revenue == the sum of fees on settled payments, to the cent
	var rev, sum int64
	e.db.QueryRow(`SELECT -balance FROM accounts WHERE code='revenue:fees:KES'`).Scan(&rev)
	e.db.QueryRow(`SELECT COALESCE(SUM(fee),0) FROM payments WHERE status='succeeded'`).Scan(&sum)
	if rev != sum {
		t.Errorf("fee revenue %d != sum of fees on succeeded payments %d", rev, sum)
	}
	e.assertLedgerHealthy()
}

func TestMerchantProfile_SettlementConfigValidation_AndMasking(t *testing.T) {
	e := newEnv(t)
	key := e.merchant("acme")
	bad := []map[string]any{
		{"settlement_schedule": "daily"}, // no destination yet
		{"settlement_provider": "nope", "settlement_destination": "123456789999"},
		{"settlement_provider": "bank", "settlement_destination": "abc"},
		{"settlement_schedule": "hourly"},
		{"settlement_min_amount": -1},
		{"monitoring_config": map[string]any{"amount_over_action": "destroy"}},
	}
	for i, body := range bad {
		if c, _ := e.adm("PATCH", "/admin/merchants/acme", body); c != 400 {
			t.Errorf("invalid config #%d %v: %d, want 400", i, body, c)
		}
	}
	if c, b := e.adm("PATCH", "/admin/merchants/acme", map[string]any{"settlement_provider": "bank", "settlement_destination": "123456789999",
		"settlement_schedule": "daily", "settlement_min_amount": 100000}); c != 200 {
		t.Fatalf("valid config: %d %v", c, b)
	}
	_, mb, _ := e.do("GET", "/v1/merchant", key, nil, nil)
	if strings.Contains(string(mb), "123456789999") || !strings.Contains(string(mb), "123******999") {
		t.Errorf("merchant view must mask the settlement account: %s", mb)
	}
	_, ab := e.adm("GET", "/admin/merchants/acme", nil)
	if ab["settlement_destination"] != "123456789999" {
		t.Errorf("admin should see the full destination: %v", ab["settlement_destination"])
	}
	_, al := e.adm("GET", "/admin/audit-log?merchant_id=acme", nil)
	if strings.Contains(fmt.Sprint(al), "123456789999") {
		t.Errorf("the audit log must not store full account numbers: %v", al)
	}
	// merchants cannot redirect their own settlements
	if c, _, _ := e.do("PATCH", "/v1/merchant", key, map[string]any{"settlement_destination": "999999999999"}, nil); c != 400 {
		t.Errorf("merchant changing the settlement destination: %d, want 400 (unknown field)", c)
	}
	if c, _, _ := e.do("PATCH", "/v1/merchant", key, map[string]any{"contact_email": "not-an-email"}, nil); c != 400 {
		t.Errorf("bad email: %d", c)
	}
}
