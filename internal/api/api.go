// Package api exposes PayFlow over HTTP.
package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/example/payflow/internal/cache"
	"github.com/example/payflow/internal/config"
	"github.com/example/payflow/internal/ledger"
	"github.com/example/payflow/internal/metrics"
	"github.com/example/payflow/internal/payments"
	"github.com/example/payflow/internal/pricing"
	"github.com/example/payflow/internal/provider"
	"github.com/example/payflow/internal/recon"
	"github.com/example/payflow/internal/webhook"
)

//go:embed dashboard.html
var dashboardHTML []byte

//go:embed operator.html
var operatorHTML []byte

//go:embed onboarding.html
var onboardingHTML []byte

type Server struct {
	DB        *sql.DB
	Payments  *payments.Service
	Recon     *recon.Service
	Cache     cache.Cache
	Cfg       config.Config
	Log       *slog.Logger
	Providers map[string]provider.Provider
	Sims      map[string]*provider.Sim // non-nil entries enable /admin/sim/* helpers

	netsOnce sync.Once
	nets     []*net.IPNet

	plansOnce  sync.Once
	plansStore *pricing.Store
}

func (s *Server) plans() *pricing.Store {
	s.plansOnce.Do(func() { s.plansStore = pricing.NewStore(s.DB) })
	return s.plansStore
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(dashboardHTML)
	})
	mux.HandleFunc("GET /onboard", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(onboardingHTML)
	})
	mux.HandleFunc("GET /operator", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(operatorHTML)
	})
	mux.HandleFunc("POST /admin/auth/login", s.ownerLogin)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })
	mux.HandleFunc("GET /readyz", s.ready)

	// Merchant API
	mux.Handle("POST /v1/payments", s.merchant(s.createPayment))
	mux.Handle("GET /v1/payments", s.merchant(s.listPayments))
	mux.Handle("GET /v1/payments/{id}", s.merchant(s.getPayment))
	mux.Handle("POST /v1/payments/{id}/refunds", s.merchant(s.createRefund))
	mux.Handle("GET /v1/payments/{id}/refunds", s.merchant(s.listRefunds))
	mux.Handle("GET /v1/balance", s.merchant(s.balance))
	mux.Handle("GET /v1/wallet/entries", s.merchant(s.walletEntries))
	mux.Handle("POST /v1/webhook-endpoints", s.merchant(s.createEndpoint))
	mux.Handle("GET /v1/webhook-endpoints", s.merchant(s.listEndpoints))
	mux.Handle("GET /v1/webhook-deliveries", s.merchant(s.listDeliveries))
	mux.Handle("POST /v1/webhook-deliveries/{id}/retry", s.merchant(s.retryDelivery))

	// Provider callbacks (authenticated by secret path token)
	mux.HandleFunc("POST /v1/callbacks/{provider}/{token}", s.callback)

	// Admin API
	s.platformRoutes(mux)
	mux.Handle("GET /admin/overview", s.admin(s.adminOverview))
	mux.Handle("GET /admin/ledger/invariants", s.admin(s.invariants))
	mux.Handle("POST /admin/reconciliation/statements/{provider}", s.admin(s.ingestStatement))
	mux.Handle("POST /admin/reconciliation/run", s.admin(s.runRecon))
	mux.Handle("GET /admin/reconciliation/discrepancies", s.admin(s.listDiscrepancies))
	mux.Handle("POST /admin/reconciliation/discrepancies/{id}/resolve", s.admin(s.resolveDiscrepancy))
	mux.Handle("POST /admin/sim/{provider}/tamper", s.admin(s.simTamper))
	mux.Handle("GET /metrics", s.admin(s.metricsHandler))

	return s.logRequests(mux)
}

// ----------------------------------------------------------- middleware --

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(c int) { w.code = c; w.ResponseWriter.WriteHeader(c) }

var reqIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{8,64}$`)

func newRequestID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

var uuidSeg = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$|^[0-9]+$`)

// routeLabel collapses ids/tokens so metric label cardinality stays bounded.
func routeLabel(path string) string {
	if strings.HasPrefix(path, "/v1/callbacks/") {
		return "/v1/callbacks/:provider/:token"
	}
	segs := strings.Split(path, "/")
	for i, sg := range segs {
		if uuidSeg.MatchString(sg) {
			segs[i] = ":id"
		}
	}
	return strings.Join(segs, "/")
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	metrics.Default.Help("payflow_http_requests_total", "HTTP requests by method, route and status.")
	metrics.Default.Help("payflow_http_request_duration_seconds", "HTTP request latency.")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rid := r.Header.Get("X-Request-ID")
		if !reqIDRe.MatchString(rid) {
			rid = newRequestID()
		}
		w.Header().Set("X-Request-ID", rid)
		sw := &statusWriter{ResponseWriter: w, code: 200}
		defer func() {
			if rec := recover(); rec != nil {
				s.Log.Error("panic in handler", "panic", rec, "path", r.URL.Path, "request_id", rid)
				writeErr(sw, 500, "internal_error", "internal error")
			}
			route := routeLabel(r.URL.Path)
			dur := time.Since(start)
			metrics.Default.Inc("payflow_http_requests_total", "method", r.Method, "route", route, "code", strconv.Itoa(sw.code))
			metrics.Default.Observe("payflow_http_request_duration_seconds", dur.Seconds(), "route", route)
			if r.URL.Path != "/healthz" && r.URL.Path != "/metrics" {
				s.Log.Info("http", "method", r.Method, "path", redact(r.URL.Path), "status", sw.code,
					"ms", dur.Milliseconds(), "request_id", rid)
			}
		}()
		next.ServeHTTP(sw, r)
	})
}

// redact hides the secret token in callback URLs from logs.
func redact(p string) string {
	if strings.HasPrefix(p, "/v1/callbacks/") {
		parts := strings.Split(p, "/")
		if len(parts) >= 5 {
			parts[4] = "***"
		}
		return strings.Join(parts, "/")
	}
	return p
}

type principal struct{ MerchantID, KeyID, Scope, Status string }

type ctxKey struct{}

func principalOf(r *http.Request) principal {
	p, _ := r.Context().Value(ctxKey{}).(principal)
	return p
}

func (s *Server) merchant(h func(http.ResponseWriter, *http.Request, string)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if tok == "" || tok == r.Header.Get("Authorization") {
			writeErr(w, 401, "unauthorized", "missing bearer token")
			return
		}
		sum := sha256.Sum256([]byte(tok))
		var pr principal
		err := s.DB.QueryRowContext(r.Context(), `
			SELECT k.id, k.scope, m.id, m.status FROM api_keys k JOIN merchants m ON m.id = k.merchant_id
			 WHERE k.key_hash=$1 AND k.revoked_at IS NULL`, hex.EncodeToString(sum[:])).
			Scan(&pr.KeyID, &pr.Scope, &pr.MerchantID, &pr.Status)
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, 401, "unauthorized", "invalid or revoked api key")
			return
		}
		if err != nil {
			s.serverError(w, err)
			return
		}
		// Closed accounts are fully blocked. Pending and suspended merchants may
		// inspect their existing data, but only active merchants can mutate it.
		if pr.Status == "closed" {
			writeErr(w, 403, "merchant_closed", "this merchant account is closed")
			return
		}
		isRead := r.Method == http.MethodGet || r.Method == http.MethodHead
		if pr.Scope == "read" && !isRead {
			writeErr(w, 403, "read_only_key", "this API key can only read")
			return
		}
		if pr.Status != "active" && !isRead {
			writeErr(w, 403, "merchant_not_active", "this merchant account is not active")
			return
		}
		if pr.Status != "active" && pr.Status != "pending_kyc" && pr.Status != "suspended" {
			writeErr(w, 403, "merchant_not_active", "this merchant account is not active")
			return
		}
		if s.Cfg.RateLimitPerMin > 0 {
			bucket := "rl:" + pr.MerchantID + ":" + strconv.FormatInt(time.Now().Unix()/60, 10)
			if !s.Cache.Allow(r.Context(), bucket, s.Cfg.RateLimitPerMin, 2*time.Minute) {
				w.Header().Set("Retry-After", "30")
				writeErr(w, 429, "rate_limited", "too many requests")
				return
			}
		}
		go s.DB.Exec(`UPDATE api_keys SET last_used_at = now() WHERE id=$1 AND (last_used_at IS NULL OR last_used_at < now() - interval '1 minute')`, pr.KeyID)
		h(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, pr)), pr.MerchantID)
	})
}

func (s *Server) admin(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		masterOK := tok != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(s.Cfg.AdminToken)) == 1
		if !masterOK && !s.validOwnerSession(tok) {
			writeErr(w, 401, "unauthorized", "owner sign-in required")
			return
		}
		h(w, r)
	})
}

// ------------------------------------------------------------- helpers --

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeRaw(w http.ResponseWriter, code int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	w.Write(body)
}

func writeErr(w http.ResponseWriter, code int, errCode, msg string) {
	e := map[string]string{"code": errCode, "message": msg}
	if rid := w.Header().Get("X-Request-ID"); rid != "" {
		e["request_id"] = rid
	}
	writeJSON(w, code, map[string]any{"error": e})
}

func (s *Server) serverError(w http.ResponseWriter, err error) {
	s.Log.Error("request failed", "err", err)
	writeErr(w, 500, "internal_error", "internal error")
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func limitParam(r *http.Request) int {
	n, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if n <= 0 || n > 100 {
		return 25
	}
	return n
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.DB.PingContext(ctx); err != nil {
		writeErr(w, 503, "not_ready", "database unavailable")
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ready"})
}

// ------------------------------------------------------------ merchants --

func (s *Server) createPayment(w http.ResponseWriter, r *http.Request, merchantID string) {
	key := r.Header.Get("Idempotency-Key")
	if key == "" || len(key) > 255 {
		writeErr(w, 400, "idempotency_key_required", "Idempotency-Key header (max 255 chars) is required")
		return
	}
	var req payments.CreateRequest
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, "invalid_json", err.Error())
		return
	}
	res, err := s.Payments.Create(r.Context(), merchantID, key, req)
	s.writeCreateResult(w, res, err)
}

// writeCreateResult maps a payment/refund creation outcome onto HTTP.
func (s *Server) writeCreateResult(w http.ResponseWriter, res *payments.CreateResult, err error) {
	switch {
	case err == nil:
		if res.Replayed {
			w.Header().Set("Idempotent-Replayed", "true")
		}
		writeRaw(w, res.Status, res.Body)
	case errors.Is(err, payments.ErrValidation):
		writeErr(w, 400, "invalid_request", err.Error())
	case errors.Is(err, payments.ErrIdempotencyMismatch):
		writeErr(w, 422, "idempotency_key_reused", "this Idempotency-Key was already used with a different request body")
	case errors.Is(err, ledger.ErrInsufficientFunds):
		writeErr(w, 422, "insufficient_funds", "wallet balance is too low for this request")
	case errors.Is(err, payments.ErrMerchantNotActive):
		writeErr(w, 403, "merchant_not_active", err.Error())
	case errors.Is(err, payments.ErrRiskBlocked):
		// Deliberately vague: do not reveal which rule fired.
		writeErr(w, 403, "risk_blocked", "this payment cannot be processed automatically; contact support quoting the request id")
	case errors.Is(err, payments.ErrNotFound):
		writeErr(w, 404, "not_found", "payment not found")
	case errors.Is(err, payments.ErrRefundExceeds):
		writeErr(w, 422, "refund_exceeds_payment", err.Error())
	case errors.Is(err, payments.ErrNotRefundable):
		writeErr(w, 409, "not_refundable", err.Error())
	default:
		s.serverError(w, err)
	}
}

func (s *Server) getPayment(w http.ResponseWriter, r *http.Request, merchantID string) {
	p, events, err := s.Payments.Get(r.Context(), merchantID, r.PathValue("id"))
	if errors.Is(err, payments.ErrNotFound) {
		writeErr(w, 404, "not_found", "payment not found")
		return
	}
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"payment": p, "events": events})
}

func (s *Server) listPayments(w http.ResponseWriter, r *http.Request, merchantID string) {
	q := r.URL.Query()
	ps, next, err := s.Payments.List(r.Context(), merchantID, q.Get("status"), limitParam(r), q.Get("cursor"))
	if errors.Is(err, payments.ErrValidation) {
		writeErr(w, 400, "invalid_request", err.Error())
		return
	}
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"data": ps, "next_cursor": next})
}

func (s *Server) balance(w http.ResponseWriter, r *http.Request, merchantID string) {
	b, err := s.Payments.Balances(r.Context(), merchantID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"available": b})
}

func (s *Server) createEndpoint(w http.ResponseWriter, r *http.Request, merchantID string) {
	var body struct {
		URL string `json:"url"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, 400, "invalid_json", err.Error())
		return
	}
	ep, err := webhook.CreateEndpoint(r.Context(), s.DB, merchantID, body.URL, s.Cfg.AllowPrivateWebhooks)
	if err != nil {
		if strings.HasPrefix(err.Error(), "url ") {
			writeErr(w, 400, "invalid_url", err.Error())
			return
		}
		s.serverError(w, err)
		return
	}
	writeJSON(w, 201, ep) // the secret is shown exactly once
}

func (s *Server) listEndpoints(w http.ResponseWriter, r *http.Request, merchantID string) {
	eps, err := webhook.ListEndpoints(r.Context(), s.DB, merchantID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"data": eps})
}

func (s *Server) listDeliveries(w http.ResponseWriter, r *http.Request, merchantID string) {
	ds, err := webhook.ListDeliveries(r.Context(), s.DB, merchantID, r.URL.Query().Get("status"), limitParam(r))
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"data": ds})
}

func (s *Server) retryDelivery(w http.ResponseWriter, r *http.Request, merchantID string) {
	ok, err := webhook.Retry(r.Context(), s.DB, merchantID, r.PathValue("id"))
	if err != nil {
		s.serverError(w, err)
		return
	}
	if !ok {
		writeErr(w, 404, "not_found", "delivery not found or already delivered")
		return
	}
	writeJSON(w, 202, map[string]string{"status": "requeued"})
}

// ------------------------------------------------------------ callbacks --

func (s *Server) callback(w http.ResponseWriter, r *http.Request) {
	name, token := r.PathValue("provider"), r.PathValue("token")
	if !s.callbackIPAllowed(r) {
		metrics.Default.Inc("payflow_callbacks_rejected_total", "reason", "ip")
		s.Log.Warn("callback from address outside allow-list", "provider", name, "ip", clientIP(r, s.Cfg.TrustXFF))
		writeErr(w, 404, "not_found", "not found")
		return
	}
	prov, ok := s.Providers[name]
	if !ok || subtle.ConstantTimeCompare([]byte(token), []byte(s.Cfg.CallbackToken(name))) != 1 {
		metrics.Default.Inc("payflow_callbacks_rejected_total", "reason", "token")
		writeErr(w, 404, "not_found", "not found") // don't reveal which part was wrong
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, 400, "bad_request", "unreadable body")
		return
	}
	cb, err := prov.ParseCallback(raw)
	if err != nil {
		s.Log.Warn("unparseable callback", "provider", name, "err", err)
		writeErr(w, 400, "bad_request", "unparseable callback")
		return
	}
	if err := s.Payments.HandleCallback(r.Context(), name, raw, cb); err != nil {
		s.serverError(w, err) // 5xx: we could not persist it, the provider may retry
		return
	}
	// Daraja's expected acknowledgement shape.
	writeJSON(w, 200, map[string]any{"ResultCode": 0, "ResultDesc": "Accepted"})
}

// ---------------------------------------------------------------- admin --

func (s *Server) invariants(w http.ResponseWriter, r *http.Request) {
	v, err := ledger.VerifyInvariants(r.Context(), s.DB)
	if err != nil {
		s.serverError(w, err)
		return
	}
	if v == nil {
		v = []string{}
	}
	writeJSON(w, 200, map[string]any{"ok": len(v) == 0, "violations": v})
}

func (s *Server) ingestStatement(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Batch string       `json:"batch"`
		Lines []recon.Line `json:"lines"`
	}
	if err := decode(r, &body); err != nil || body.Batch == "" {
		writeErr(w, 400, "invalid_request", "batch and lines are required")
		return
	}
	n, err := s.Recon.IngestStatement(r.Context(), r.PathValue("provider"), body.Batch, body.Lines)
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, map[string]int{"inserted": n})
}

func (s *Server) runRecon(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	prov := q.Get("provider")
	if prov == "" {
		writeErr(w, 400, "invalid_request", "provider is required")
		return
	}
	to, from := time.Now().Add(time.Minute), time.Now().Add(-24*time.Hour)
	if v := q.Get("from"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeErr(w, 400, "invalid_request", "from must be RFC3339")
			return
		}
		from = t
	}
	if v := q.Get("to"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeErr(w, 400, "invalid_request", "to must be RFC3339")
			return
		}
		to = t
	}
	grace := 2 * time.Minute
	if v := q.Get("grace_seconds"); v != "" {
		n, _ := strconv.Atoi(v)
		grace = time.Duration(n) * time.Second
	}
	rep, err := s.Recon.Run(r.Context(), prov, from, to, grace)
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, rep)
}

func (s *Server) listDiscrepancies(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ds, err := s.Recon.List(r.Context(), q.Get("provider"), q.Get("include_resolved") == "true", limitParam(r))
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"data": ds})
}

func (s *Server) resolveDiscrepancy(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	ok, err := s.Recon.Resolve(r.Context(), id)
	if err != nil {
		s.serverError(w, err)
		return
	}
	if !ok {
		writeErr(w, 404, "not_found", "discrepancy not found")
		return
	}
	writeJSON(w, 200, map[string]string{"status": "resolved"})
}

// simTamper corrupts a simulated provider's statement so reconciliation has
// something to find. Only available when the provider is a simulator.
func (s *Server) simTamper(w http.ResponseWriter, r *http.Request) {
	sim := s.Sims[r.PathValue("provider")]
	if sim == nil {
		writeErr(w, 404, "not_found", "provider is not a simulator")
		return
	}
	if err := sim.Tamper(r.URL.Query().Get("ref"), r.URL.Query().Get("mode")); err != nil {
		writeErr(w, 400, "invalid_request", err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "tampered"})
}

// ------------------------------------------------- callback IP allow-list --

// clientIP returns the caller's address. With trustXFF it uses the LAST X-Forwarded-For
// entry (the one appended by our own trusted proxy; earlier entries are client-supplied
// and spoofable).
func clientIP(r *http.Request, trustXFF bool) net.IP {
	if trustXFF {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			return net.ParseIP(strings.TrimSpace(parts[len(parts)-1]))
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return net.ParseIP(host)
}

func (s *Server) callbackIPAllowed(r *http.Request) bool {
	s.netsOnce.Do(func() {
		for _, c := range strings.Split(s.Cfg.CallbackAllowedCIDRs, ",") {
			c = strings.TrimSpace(c)
			if c == "" {
				continue
			}
			if !strings.Contains(c, "/") { // bare IP
				if strings.Contains(c, ":") {
					c += "/128"
				} else {
					c += "/32"
				}
			}
			if _, n, err := net.ParseCIDR(c); err == nil {
				s.nets = append(s.nets, n)
			} else {
				s.Log.Error("ignoring invalid CALLBACK_ALLOWED_CIDRS entry", "entry", c)
			}
		}
	})
	if len(s.nets) == 0 {
		return strings.TrimSpace(s.Cfg.CallbackAllowedCIDRs) == "" // nothing configured: allow; all entries invalid: deny
	}
	ip := clientIP(r, s.Cfg.TrustXFF)
	for _, n := range s.nets {
		if ip != nil && n.Contains(ip) {
			return true
		}
	}
	return false
}

func (s *Server) metricsHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	metrics.Default.Write(w)
}

func (s *Server) walletEntries(w http.ResponseWriter, r *http.Request, merchantID string) {
	q := r.URL.Query()
	cur := q.Get("currency")
	if cur == "" {
		cur = s.Cfg.Currency
	}
	es, next, err := s.Payments.Statement(r.Context(), merchantID, cur, limitParam(r), q.Get("cursor"))
	if errors.Is(err, payments.ErrValidation) {
		writeErr(w, 400, "invalid_request", err.Error())
		return
	}
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"currency": cur, "data": es, "next_cursor": next})
}
