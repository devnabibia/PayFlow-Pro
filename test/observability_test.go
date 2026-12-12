package test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/example/payflow/internal/metrics"
)

func TestMetricsEndpoint(t *testing.T) {
	e := newEnv(t)
	metrics.Default.AddCollector(metrics.DBCollector(e.db, 0))
	key := e.merchant("acme")
	id := e.mustCreate(key, "k1", collection("mpesa", "254712345555", 100000))
	e.waitStatus(id, "succeeded")
	e.do("GET", "/v1/payments/"+id, key, nil, nil)

	if code, _, _ := e.do("GET", "/metrics", "", nil, nil); code != 401 {
		t.Errorf("unauthenticated /metrics: %d, want 401", code)
	}
	code, b, h := e.do("GET", "/metrics", e.admin, nil, nil)
	if code != 200 || !strings.HasPrefix(h.Get("Content-Type"), "text/plain") {
		t.Fatalf("metrics: %d %s", code, h.Get("Content-Type"))
	}
	out := string(b)
	for _, want := range []string{
		`payflow_payments{status="succeeded"} 1`,                             // scrape-time DB gauge
		`payflow_payments_created_total{kind="collection",provider="mpesa"}`, // in-process counter
		`payflow_provider_calls_total{provider="mpesa",kind="collection",result="ok"}`,
		`payflow_callbacks_total{provider="mpesa",result="applied"}`,
		`route="/v1/payments/:id"`, // ids collapsed to a bounded label
		`payflow_http_request_duration_seconds_bucket{route="/v1/payments",le="+Inf"}`,
		"payflow_oldest_pending_payment_seconds",
		"payflow_callbacks_unprocessed 0",
		"# TYPE payflow_http_requests_total counter",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics output missing %q", want)
		}
	}
	if regexp.MustCompile(`route="[^"]*[0-9a-f]{8}-[0-9a-f]{4}`).MatchString(out) {
		t.Error("raw ids leaked into a route label (unbounded cardinality)")
	}
}

func TestRequestIDs(t *testing.T) {
	e := newEnv(t)
	_, _, h := e.do("GET", "/healthz", "", nil, nil)
	if len(h.Get("X-Request-ID")) < 8 {
		t.Errorf("no request id generated: %q", h.Get("X-Request-ID"))
	}
	_, _, h = e.do("GET", "/healthz", "", nil, map[string]string{"X-Request-ID": "trace-abc-12345"})
	if h.Get("X-Request-ID") != "trace-abc-12345" {
		t.Errorf("caller's request id not propagated: %q", h.Get("X-Request-ID"))
	}
	_, _, h = e.do("GET", "/healthz", "", nil, map[string]string{"X-Request-ID": "bad id\twith junk"})
	if h.Get("X-Request-ID") == "bad id\twith junk" {
		t.Error("an unsafe request id must be replaced, not echoed")
	}
	// error bodies carry it so a support ticket can be traced to a log line
	_, b, h := e.do("GET", "/v1/balance", "wrong-key", nil, nil)
	if !strings.Contains(string(b), h.Get("X-Request-ID")) {
		t.Errorf("error body lacks request_id: %s", b)
	}
}

func TestCallbackAllowList_Enforced(t *testing.T) {
	// Only 10.0.0.0/8 may call back: the simulator (127.0.0.1) and a forged request are refused.
	e := newEnv(t, opts{callbackCIDRs: "10.0.0.0/8"})
	key := e.merchant("acme")
	id := e.mustCreate(key, "k1", collection("mpesa", "254712342222", 100000))
	waitFor(t, 5e9, "processing", func() bool { return e.status(id) == "processing" })
	if code := e.forgeCallback("mpesa", e.providerRef(id), true, 1000); code != 404 {
		t.Errorf("callback from a non-allow-listed address: %d, want 404", code)
	}
	if c := e.count(`SELECT count(*) FROM provider_callbacks`); c != 0 {
		t.Errorf("a rejected callback must not even be stored, got %d rows", c)
	}
	_, b, _ := e.do("GET", "/metrics", e.admin, nil, nil)
	if !strings.Contains(string(b), `payflow_callbacks_rejected_total{reason="ip"}`) {
		t.Errorf("rejection not counted")
	}

	// And with the loopback range allowed, the same call is accepted.
	e2 := newEnv(t, opts{callbackCIDRs: "127.0.0.0/8"})
	key2 := e2.merchant("acme")
	id2 := e2.mustCreate(key2, "k1", collection("mpesa", "254712345555", 100000))
	e2.waitStatus(id2, "succeeded")
}
