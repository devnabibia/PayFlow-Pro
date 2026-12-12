// Package test holds end-to-end tests. They start the real API, workers, simulated
// providers and a throw-away Postgres database per test. Set TEST_DATABASE_URL to a
// Postgres server you can create databases on (default: local payflow/payflow);
// tests are skipped if it is unreachable.
package test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/example/payflow/internal/api"
	"github.com/example/payflow/internal/cache"
	"github.com/example/payflow/internal/config"
	"github.com/example/payflow/internal/db"
	"github.com/example/payflow/internal/payments"
	"github.com/example/payflow/internal/provider"
	"github.com/example/payflow/internal/recon"
	"github.com/example/payflow/internal/webhook"
)

type opts struct {
	firstStatusWait time.Duration
	webhookAttempts int
	webhookLease    time.Duration
	redisURL        string // when set, the real Redis-backed cache/rate limiter is used
	rateLimit       int    // requests per minute per merchant (needs redisURL to take effect)
	callbackCIDRs   string
	darajaNoB2C     bool          // real Daraja adapter WITHOUT B2C credentials
	darajaTimeout   time.Duration // adapter HTTP timeout (default 15s)
	daraja          *mockDaraja   // when set, "mpesa" is the real Daraja adapter talking to this mock
}

type env struct {
	t     *testing.T
	db    *sql.DB
	ts    *httptest.Server
	cfg   config.Config
	svc   *payments.Service
	disp  *webhook.Dispatcher
	sims  map[string]*provider.Sim
	provs map[string]provider.Provider
	recon *recon.Service
	admin string
}

func newEnv(t *testing.T, o ...opts) *env {
	t.Helper()
	var op opts
	if len(o) > 0 {
		op = o[0]
	}
	if op.firstStatusWait == 0 {
		op.firstStatusWait = 300 * time.Millisecond
	}
	if op.webhookAttempts == 0 {
		op.webhookAttempts = 10
	}
	if op.webhookLease == 0 {
		op.webhookLease = 5 * time.Second
	}

	adminDSN := os.Getenv("TEST_DATABASE_URL")
	if adminDSN == "" {
		adminDSN = "postgres://payflow:payflow@localhost:5432/postgres?sslmode=disable"
	}
	admin, err := sql.Open("postgres", adminDSN)
	if err == nil {
		err = admin.Ping()
	}
	if err != nil {
		t.Skipf("postgres not reachable (%v); skipping integration test", err)
	}
	name := fmt.Sprintf("payflow_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	dsn := strings.Replace(adminDSN, "/postgres?", "/"+name+"?", 1)

	ctx, cancel := context.WithCancel(context.Background())
	database, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, database); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewUnstartedServer(http.NotFoundHandler())
	ts.Start()
	cfg := config.Load()
	cfg.PublicBaseURL, cfg.AdminToken, cfg.AllowPrivateWebhooks, cfg.RateLimitPerMin = ts.URL, "admin", true, op.rateLimit
	cfg.CallbackAllowedCIDRs = op.callbackCIDRs

	log := quietLogger()
	var cch cache.Cache = cache.Noop{}
	if op.redisURL != "" {
		rc, err := cache.NewRedis(op.redisURL, log)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { rc.Close() })
		cch = rc
	}
	sims := map[string]*provider.Sim{}
	provs := map[string]provider.Provider{}
	for _, n := range []string{"mpesa", "bank"} {
		s := provider.NewSim(n, provider.SimConfig{}, cfg.CallbackURL(n)) // zero delay, no random failures
		s.Log = log
		sims[n], provs[n] = s, s
	}
	if op.daraja != nil && op.darajaNoB2C {
		op.daraja.initiator, op.daraja.initiatorPass, op.daraja.certPEM = "", "", nil
	}
	if op.daraja != nil {
		delete(sims, "mpesa")
		provs["mpesa"] = provider.NewMPesa(provider.MPesaConfig{
			BaseURL: op.daraja.srv.URL, ConsumerKey: op.daraja.key, ConsumerSecret: op.daraja.secret,
			ShortCode: op.daraja.shortcode, PassKey: op.daraja.passkey, CallbackURL: cfg.CallbackURL("mpesa"), Timeout: op.darajaTimeout,
			InitiatorName: op.daraja.initiator, InitiatorPassword: op.daraja.initiatorPass, CertPEM: op.daraja.certPEM,
		})
	}
	st := payments.DefaultSettings()
	st.FirstStatusWait, st.StatusLease, st.PollInterval, st.InitLease = op.firstStatusWait, 200*time.Millisecond, 20*time.Millisecond, 300*time.Millisecond
	svc := payments.New(database, provs, cch, log, st)
	reconSvc := &recon.Service{DB: database, Providers: provs}
	disp := webhook.NewDispatcher(database, log, op.webhookAttempts, true)
	disp.Poll, disp.Lease = 20*time.Millisecond, op.webhookLease
	disp.BackoffFn = func(int) time.Duration { return 50 * time.Millisecond }

	srv := &api.Server{DB: database, Payments: svc, Recon: reconSvc, Cache: cch, Cfg: cfg, Log: log,
		Providers: provs, Sims: sims}
	ts.Config.Handler = srv.Handler()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); svc.RunWorkers(ctx) }()
	go func() { defer wg.Done(); disp.Run(ctx) }()

	t.Cleanup(func() {
		cancel()
		wg.Wait()
		ts.Close()
		database.Close()
		admin.Exec("DROP DATABASE " + name + " WITH (FORCE)")
		admin.Close()
	})
	return &env{t: t, db: database, ts: ts, cfg: cfg, svc: svc, disp: disp, sims: sims, provs: provs, recon: reconSvc, admin: "admin"}
}

// ---------------------------------------------------------------- helpers --

func (e *env) do(method, path, token string, body any, hdr map[string]string) (int, []byte, http.Header) {
	e.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		rd = bytes.NewReader(b)
	default:
		j, _ := json.Marshal(b)
		rd = bytes.NewReader(j)
	}
	req, _ := http.NewRequest(method, e.ts.URL+path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b, resp.Header
}

func (e *env) merchant(id string) string {
	e.t.Helper()
	code, b, _ := e.do("POST", "/admin/merchants", e.admin, map[string]string{"id": id, "name": id}, nil)
	if code != 201 {
		e.t.Fatalf("create merchant: %d %s", code, b)
	}
	var out map[string]string
	json.Unmarshal(b, &out)
	return out["api_key"]
}

type pay map[string]any

func (e *env) createPayment(key, idem string, body map[string]any) (int, pay) {
	e.t.Helper()
	code, b, _ := e.do("POST", "/v1/payments", key, body, map[string]string{"Idempotency-Key": idem})
	var p pay
	json.Unmarshal(b, &p)
	if code != 202 {
		p = pay{"raw": string(b)}
		json.Unmarshal(b, &p)
	}
	return code, p
}

func collection(provider, dest string, amount int64) map[string]any {
	return map[string]any{"kind": "collection", "provider": provider, "amount": amount,
		"currency": "KES", "destination": dest, "reference": "t"}
}

func payout(dest string, amount int64) map[string]any {
	return map[string]any{"kind": "payout", "provider": "bank", "amount": amount, "currency": "KES", "destination": dest}
}

func (e *env) mustCreate(key, idem string, body map[string]any) string {
	e.t.Helper()
	code, p := e.createPayment(key, idem, body)
	if code != 202 {
		e.t.Fatalf("create payment: %d %v", code, p)
	}
	return p["id"].(string)
}

func (e *env) status(id string) string {
	var s string
	e.db.QueryRow(`SELECT status FROM payments WHERE id=$1`, id).Scan(&s)
	return s
}

func (e *env) waitStatus(id, want string) {
	e.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if e.status(id) == want {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	var reason sql.NullString
	e.db.QueryRow(`SELECT failure_reason FROM payments WHERE id=$1`, id).Scan(&reason)
	e.t.Fatalf("payment %s: wanted status %q, still %q (failure_reason=%q)", id, want, e.status(id), reason.String)
}

func (e *env) count(q string, args ...any) int {
	var n int
	if err := e.db.QueryRow(q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) balance(key string) int64 {
	e.t.Helper()
	_, b, _ := e.do("GET", "/v1/balance", key, nil, nil)
	var out struct {
		Available map[string]int64 `json:"available"`
	}
	json.Unmarshal(b, &out)
	return out.Available["KES"]
}

func (e *env) assertLedgerHealthy() {
	e.t.Helper()
	_, b, _ := e.do("GET", "/admin/ledger/invariants", e.admin, nil, nil)
	var out struct {
		OK         bool     `json:"ok"`
		Violations []string `json:"violations"`
	}
	json.Unmarshal(b, &out)
	if !out.OK {
		e.t.Fatalf("ledger invariants violated: %v", out.Violations)
	}
}

func (e *env) providerRef(id string) string {
	var ref sql.NullString
	e.db.QueryRow(`SELECT provider_ref FROM payments WHERE id=$1`, id).Scan(&ref)
	return ref.String
}

func (e *env) forgeCallback(provName, ref string, success bool, shillings float64) int {
	e.t.Helper()
	var body []byte
	if provName == "mpesa" {
		stk := map[string]any{"MerchantRequestID": "x", "CheckoutRequestID": ref}
		if success {
			stk["ResultCode"], stk["ResultDesc"] = 0, "ok"
			stk["CallbackMetadata"] = map[string]any{"Item": []map[string]any{
				{"Name": "Amount", "Value": shillings}, {"Name": "MpesaReceiptNumber", "Value": "FORGED001"}}}
		} else {
			stk["ResultCode"], stk["ResultDesc"] = 1, "declined"
		}
		body, _ = json.Marshal(map[string]any{"Body": map[string]any{"stkCallback": stk}})
	}
	path := strings.TrimPrefix(e.cfg.CallbackURL(provName), e.ts.URL)
	code, _, _ := e.do("POST", path, "", body, nil)
	return code
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// receiver is a merchant webhook endpoint that verifies signatures.
type receiver struct {
	srv     *httptest.Server
	mu      sync.Mutex
	secret  string
	calls   atomic.Int32
	failN   atomic.Int32 // fail this many calls first
	healthy atomic.Bool  // when false, always 500
	got     []received
}

type received struct {
	eventID, typ string
	attempt      string
	sigOK        bool
	data         map[string]any
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{}
	r.healthy.Store(true)
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		n := r.calls.Add(1)
		r.mu.Lock()
		sec := r.secret
		r.mu.Unlock()
		sigOK := webhook.Verify(sec, req.Header.Get("X-PayFlow-Signature"), body, 5*time.Minute, time.Now()) == nil
		if !r.healthy.Load() || n <= r.failN.Load() {
			// still record the attempt for assertions about retries
			r.mu.Lock()
			r.got = append(r.got, received{eventID: req.Header.Get("X-PayFlow-Event-Id"), attempt: req.Header.Get("X-PayFlow-Delivery-Attempt"), sigOK: sigOK, typ: "FAILED"})
			r.mu.Unlock()
			w.WriteHeader(500)
			return
		}
		var env struct {
			ID   string         `json:"id"`
			Type string         `json:"type"`
			Data map[string]any `json:"data"`
		}
		json.Unmarshal(body, &env)
		r.mu.Lock()
		r.got = append(r.got, received{eventID: env.ID, typ: env.Type, attempt: req.Header.Get("X-PayFlow-Delivery-Attempt"), sigOK: sigOK, data: env.Data})
		r.mu.Unlock()
		w.WriteHeader(200)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *receiver) register(e *env, key string) {
	e.t.Helper()
	code, b, _ := e.do("POST", "/v1/webhook-endpoints", key, map[string]string{"url": r.srv.URL}, nil)
	if code != 201 {
		e.t.Fatalf("register endpoint: %d %s", code, b)
	}
	var ep struct{ Secret string }
	json.Unmarshal(b, &ep)
	r.mu.Lock()
	r.secret = ep.Secret
	r.mu.Unlock()
}

func (r *receiver) successes(typ string) []received {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []received
	for _, g := range r.got {
		if g.typ == typ {
			out = append(out, g)
		}
	}
	return out
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }
