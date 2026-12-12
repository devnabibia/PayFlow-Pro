package test

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// redisEnv runs the engine against a real Redis (DB 15, flushed). Skips if none is reachable.
func redisEnv(t *testing.T, o opts) (*env, *redis.Client) {
	t.Helper()
	url := os.Getenv("TEST_REDIS_URL")
	if url == "" {
		url = "redis://localhost:6379/15"
	}
	opt, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	rc := redis.NewClient(opt)
	t.Cleanup(func() { rc.Close() })
	if err := rc.Ping(context.Background()).Err(); err != nil {
		t.Skipf("redis not reachable (%v); skipping", err)
	}
	rc.FlushDB(context.Background())
	o.redisURL = url
	return newEnv(t, o), rc
}

func TestRedis_ReplayIsServedFromCache(t *testing.T) {
	e, rc := redisEnv(t, opts{})
	key := e.merchant("acme")
	body := collection("mpesa", "254712345555", 100000)
	hdr := map[string]string{"Idempotency-Key": "order-1"}

	code, first, _ := e.do("POST", "/v1/payments", key, body, hdr)
	if code != 202 {
		t.Fatalf("create: %d %s", code, first)
	}
	if ttl := rc.TTL(context.Background(), "idem:acme:order-1").Val(); ttl < 23*time.Hour || ttl > 24*time.Hour {
		t.Errorf("cache TTL = %s, want ~24h", ttl)
	}

	// Remove the authoritative Postgres record. A replay can now only come from Redis.
	if _, err := e.db.Exec(`DELETE FROM idempotency_keys`); err != nil {
		t.Fatal(err)
	}
	code, again, h := e.do("POST", "/v1/payments", key, body, hdr)
	if code != 202 || h.Get("Idempotent-Replayed") != "true" || string(again) != string(first) {
		t.Errorf("replay from Redis: %d replayed=%q identical=%v", code, h.Get("Idempotent-Replayed"), string(again) == string(first))
	}
	if c := e.count(`SELECT count(*) FROM payments`); c != 1 {
		t.Errorf("payments = %d; the cache hit must not create another", c)
	}
	// Reuse with a different body is rejected from the cache too.
	if code, _, _ := e.do("POST", "/v1/payments", key, collection("mpesa", "254712345555", 999900), hdr); code != 422 {
		t.Errorf("mismatch via cache: %d, want 422", code)
	}
	_, m, _ := e.do("GET", "/metrics", e.admin, nil, nil)
	if !strings.Contains(string(m), `payflow_idempotent_replays_total{source="redis"}`) {
		t.Errorf("redis replay not counted in metrics")
	}
}

func TestRedis_RateLimitPerMerchant(t *testing.T) {
	e, _ := redisEnv(t, opts{rateLimit: 5})
	a, b := e.merchant("acme"), e.merchant("globex")
	for i := 1; i <= 5; i++ {
		if code, _, _ := e.do("GET", "/v1/balance", a, nil, nil); code != 200 {
			t.Fatalf("request %d: %d, want 200", i, code)
		}
	}
	code, body, h := e.do("GET", "/v1/balance", a, nil, nil)
	if code != http.StatusTooManyRequests || h.Get("Retry-After") == "" {
		t.Errorf("6th request: %d retry-after=%q %s, want 429", code, h.Get("Retry-After"), body)
	}
	if code, _, _ := e.do("GET", "/v1/balance", b, nil, nil); code != 200 {
		t.Errorf("another merchant must have its own budget, got %d", code)
	}
	// Health and provider callbacks are never throttled by merchant limits.
	if code, _, _ := e.do("GET", "/healthz", "", nil, nil); code != 200 {
		t.Errorf("healthz throttled: %d", code)
	}
}

// With Redis completely unreachable the system must stay correct: Postgres alone
// serialises duplicates, and the rate limiter fails open rather than taking payments down.
func TestRedis_DownFailsOpen_PostgresStillAuthoritative(t *testing.T) {
	e := newEnv(t, opts{redisURL: "redis://127.0.0.1:1/0", rateLimit: 5})
	key := e.merchant("acme")
	body := collection("mpesa", "254712345555", 100000)

	var wg sync.WaitGroup
	codes := make([]int, 40)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i], _, _ = e.do("POST", "/v1/payments", key, body, map[string]string{"Idempotency-Key": "same"})
		}(i)
	}
	wg.Wait()
	for i, c := range codes {
		if c != 202 {
			t.Fatalf("request %d: %d; a dead Redis must not fail (or throttle) requests", i, c)
		}
	}
	if c := e.count(`SELECT count(*) FROM payments`); c != 1 {
		t.Fatalf("payments = %d, want exactly 1 even with Redis down", c)
	}
	e.assertLedgerHealthy()
}
