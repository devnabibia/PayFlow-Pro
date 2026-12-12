package test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/example/payflow/internal/db"
	"github.com/example/payflow/internal/ledger"
)

// A database created by the first release (migration 001) and holding real data must
// upgrade in place: keys keep working, payments and ledger survive, invariants hold.
func TestMigration_UpgradesAPopulatedV1DatabaseInPlace(t *testing.T) {
	adminDSN := os.Getenv("TEST_DATABASE_URL")
	if adminDSN == "" {
		adminDSN = "postgres://payflow:payflow@localhost:5432/postgres?sslmode=disable"
	}
	admin, err := sql.Open("postgres", adminDSN)
	if err == nil {
		err = admin.Ping()
	}
	if err != nil {
		t.Skipf("postgres not reachable: %v", err)
	}
	name := fmt.Sprintf("payflow_upgrade_%d", time.Now().UnixNano())
	admin.Exec("CREATE DATABASE " + name)
	t.Cleanup(func() { admin.Exec("DROP DATABASE " + name + " WITH (FORCE)"); admin.Close() })
	d, err := db.Open(context.Background(), strings.Replace(adminDSN, "/postgres?", "/"+name+"?", 1))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx := context.Background()

	// 1. build a v1 database exactly as the first release did, and put data in it
	v1, err := os.ReadFile("../internal/db/migrations/001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(string(v1)); err != nil {
		t.Fatal(err)
	}
	d.Exec(`CREATE TABLE schema_migrations (version text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`)
	d.Exec(`INSERT INTO schema_migrations(version) VALUES ('001_init.sql')`)
	sum := sha256.Sum256([]byte("pf_oldkey123"))
	oldHash := hex.EncodeToString(sum[:])
	must(t, exec(d, `INSERT INTO merchants (id, name, api_key_hash) VALUES ('legacy','Legacy Co',$1)`, oldHash))
	must(t, exec(d, `INSERT INTO payments (id, merchant_id, kind, provider, amount, fee, currency, destination, status)
	                 VALUES ('11111111-1111-1111-1111-111111111111','legacy','collection','mpesa',100000,1500,'KES','254712349999','succeeded')`))
	for _, a := range []string{"merchant:legacy:wallet:KES|liability|C", "provider:mpesa:clearing:KES|asset|D", "revenue:fees:KES|revenue|C"} {
		p := strings.Split(a, "|")
		must(t, exec(d, `INSERT INTO accounts (code,name,type,normal_side,currency,allow_overdraft) VALUES ($1,$1,$2,$3,'KES',true)`, p[0], p[1], p[2]))
	}
	tx, _ := d.Begin()
	if _, err := ledger.Post(ctx, tx, ledger.Posting{Reference: "payment:11111111-1111-1111-1111-111111111111:settle", Description: "legacy", Currency: "KES",
		Entries: []ledger.Entry{{Account: "provider:mpesa:clearing:KES", Amount: 100000}, {Account: "merchant:legacy:wallet:KES", Amount: -98500}, {Account: "revenue:fees:KES", Amount: -1500}}}); err != nil {
		t.Fatal(err)
	}
	must(t, tx.Commit())

	// 2. upgrade
	if err := db.Migrate(ctx, d); err != nil {
		t.Fatalf("upgrade failed: %v", err)
	}
	if err := db.Migrate(ctx, d); err != nil { // and migrating again is a no-op
		t.Fatalf("re-running migrations failed: %v", err)
	}

	// 3. the legacy API key still authenticates, as a full-access key
	var merchant, scope string
	if err := d.QueryRow(`SELECT m.id, k.scope FROM api_keys k JOIN merchants m ON m.id=k.merchant_id WHERE k.key_hash=$1 AND k.revoked_at IS NULL`, oldHash).Scan(&merchant, &scope); err != nil || merchant != "legacy" || scope != "full" {
		t.Errorf("legacy key lookup: %v %s %s", err, merchant, scope)
	}
	var plan, status string
	d.QueryRow(`SELECT plan_id, status FROM merchants WHERE id='legacy'`).Scan(&plan, &status)
	if plan != "standard" || status != "active" {
		t.Errorf("legacy merchant upgraded to plan=%s status=%s, want standard/active", plan, status)
	}
	var cols int
	d.QueryRow(`SELECT count(*) FROM information_schema.columns WHERE table_name='merchants' AND column_name='api_key_hash'`).Scan(&cols)
	if cols != 0 {
		t.Errorf("the old key hash column should be gone (hashes live only in api_keys)")
	}
	// 4. data intact and new rules in force
	var amt, refunded int64
	var origin string
	d.QueryRow(`SELECT amount, refunded_amount, origin FROM payments WHERE id='11111111-1111-1111-1111-111111111111'`).Scan(&amt, &refunded, &origin)
	if amt != 100000 || refunded != 0 || origin != "api" {
		t.Errorf("legacy payment changed: %d %d %s", amt, refunded, origin)
	}
	if _, err := d.Exec(`INSERT INTO payments (merchant_id, kind, provider, amount, currency, destination, status, parent_payment_id)
		VALUES ('legacy','refund','mpesa',500,'KES','254712349999','pending','11111111-1111-1111-1111-111111111111')`); err != nil {
		t.Errorf("refund kind not accepted after upgrade: %v", err)
	}
	if _, err := d.Exec(`UPDATE payments SET refunded_amount = 999999 WHERE id='11111111-1111-1111-1111-111111111111'`); err == nil {
		t.Errorf("refunded_amount above the payment amount must be rejected by the database")
	}
	if v, err := ledger.VerifyInvariants(ctx, d); err != nil || len(v) != 0 {
		t.Errorf("ledger invariants after upgrade: %v %v", v, err)
	}
}

func exec(d *sql.DB, q string, a ...any) error { _, err := d.Exec(q, a...); return err }
