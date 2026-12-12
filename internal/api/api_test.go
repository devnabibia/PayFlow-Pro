package api

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientIP_XFFSpoofing(t *testing.T) {
	r := httptest.NewRequest("POST", "/", nil)
	r.RemoteAddr = "203.0.113.9:4444"
	// The client forges the first entry; our proxy appended the real one last.
	r.Header.Set("X-Forwarded-For", "10.0.0.1, 198.51.100.7")

	if got := clientIP(r, false).String(); got != "203.0.113.9" {
		t.Errorf("XFF must be ignored unless trusted, got %s", got)
	}
	if got := clientIP(r, true).String(); got != "198.51.100.7" {
		t.Errorf("trusted XFF must use the LAST entry (not the spoofable first), got %s", got)
	}
}

func TestRouteLabel_BoundedCardinality(t *testing.T) {
	cases := map[string]string{
		"/v1/payments/6f1c2e3a-1111-4222-8333-444455556666":         "/v1/payments/:id",
		"/v1/payments/6f1c2e3a-1111-4222-8333-444455556666/reverse": "/v1/payments/:id/reverse",
		"/v1/callbacks/mpesa/0123456789abcdef0123456789abcdef":      "/v1/callbacks/:provider/:token",
		"/admin/reconciliation/discrepancies/42/resolve":            "/admin/reconciliation/discrepancies/:id/resolve",
		"/v1/balance": "/v1/balance",
	}
	for in, want := range cases {
		if got := routeLabel(in); got != want {
			t.Errorf("routeLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCallbackIPAllowed(t *testing.T) {
	mk := func(cidrs string) *Server {
		s := &Server{}
		s.Cfg.CallbackAllowedCIDRs = cidrs
		s.Log = nopLogger()
		return s
	}
	req := func(ip string) *http.Request {
		r := httptest.NewRequest("POST", "/", nil)
		r.RemoteAddr = ip + ":1234"
		return r
	}
	if !mk("").callbackIPAllowed(req("8.8.8.8")) {
		t.Error("empty allow-list must allow everyone")
	}
	s := mk("196.201.214.0/24, 10.1.2.3")
	for ip, want := range map[string]bool{"196.201.214.200": true, "10.1.2.3": true, "10.1.2.4": false, "8.8.8.8": false} {
		if got := s.callbackIPAllowed(req(ip)); got != want {
			t.Errorf("%s allowed=%v, want %v", ip, got, want)
		}
	}
	if mk("not-a-cidr").callbackIPAllowed(req("8.8.8.8")) {
		t.Error("a misconfigured (all-invalid) allow-list must fail closed, not open")
	}
}

func nopLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
