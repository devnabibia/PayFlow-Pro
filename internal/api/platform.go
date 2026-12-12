package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/example/payflow/internal/monitoring"
	"github.com/example/payflow/internal/payments"
	"github.com/example/payflow/internal/pricing"
)

func (s *Server) platformRoutes(mux *http.ServeMux) {
	// public merchant onboarding
	mux.HandleFunc("GET /v1/onboarding/plans", s.onboardingPlans)
	mux.HandleFunc("POST /v1/onboarding/applications", s.submitOnboardingApplication)

	// merchant self-service
	mux.Handle("GET /v1/merchant", s.merchant(s.getMerchant))
	mux.Handle("PATCH /v1/merchant", s.merchant(s.patchMerchant))
	mux.Handle("POST /v1/api-keys", s.merchant(s.createKey))
	mux.Handle("GET /v1/api-keys", s.merchant(s.listKeys))
	mux.Handle("DELETE /v1/api-keys/{id}", s.merchant(s.revokeKey))
	mux.Handle("GET /v1/plan", s.merchant(s.getPlan))
	mux.Handle("GET /v1/fees/quote", s.merchant(s.feeQuote))

	// admin: merchant applications, merchants, plans, audit
	mux.Handle("GET /admin/applications", s.admin(s.listApplications))
	mux.Handle("PATCH /admin/applications/{id}", s.admin(s.updateApplication))
	mux.Handle("POST /admin/applications/{id}/approve", s.admin(s.approveApplication))
	mux.Handle("POST /admin/merchants", s.admin(s.createMerchant))
	mux.Handle("GET /admin/merchants", s.admin(s.listMerchants))
	mux.Handle("GET /admin/merchants/{id}", s.admin(s.adminGetMerchant))
	mux.Handle("PATCH /admin/merchants/{id}", s.admin(s.adminPatchMerchant))
	mux.Handle("GET /admin/plans", s.admin(s.listPlans))
	mux.Handle("PUT /admin/plans/{id}", s.admin(s.putPlan))
	mux.Handle("GET /admin/audit-log", s.admin(s.auditLog))
	mux.Handle("POST /admin/payments/{id}/void", s.admin(s.voidPayment))

	s.opsRoutes(mux)
}

// audit appends to the immutable audit log. Failures are logged, never fatal: an
// operator action should not be lost because the log write hiccuped, but it is loud.
func (s *Server) audit(ctx context.Context, action, merchantID string, detail any) {
	b, _ := json.Marshal(detail)
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO audit_log (actor, action, merchant_id, detail) VALUES ('admin',$1,NULLIF($2,''),$3)`,
		action, merchantID, b); err != nil {
		s.Log.Error("audit log write failed", "action", action, "err", err)
	}
}

func newAPIKey() (key, prefix, hash string) {
	b := make([]byte, 24)
	rand.Read(b)
	key = "pf_" + hex.EncodeToString(b)
	sum := sha256.Sum256([]byte(key))
	return key, key[:9], hex.EncodeToString(sum[:])
}

func maskDest(d string) string {
	if len(d) <= 6 {
		return strings.Repeat("*", len(d))
	}
	return d[:3] + strings.Repeat("*", len(d)-6) + d[len(d)-3:]
}

// ------------------------------------------------------- merchant profile --

type merchantView struct {
	ID                    string        `json:"id"`
	Name                  string        `json:"name"`
	Status                string        `json:"status"`
	ContactEmail          string        `json:"contact_email"`
	Plan                  *pricing.Plan `json:"plan,omitempty"`
	AutoRefundDuplicates  bool          `json:"auto_refund_duplicates"`
	SettlementProvider    *string       `json:"settlement_provider"`
	SettlementDestination *string       `json:"settlement_destination"`
	SettlementSchedule    string        `json:"settlement_schedule"`
	SettlementMinAmount   int64         `json:"settlement_min_amount"`
	KYCNote               string        `json:"kyc_note,omitempty"`
	MonitoringConfig      any           `json:"monitoring_config,omitempty"`
	CreatedAt             time.Time     `json:"created_at"`
}

func (s *Server) loadMerchant(ctx context.Context, id string, admin bool) (*merchantView, error) {
	var m merchantView
	var prov, dest sql.NullString
	var planID string
	var mon []byte
	err := s.DB.QueryRowContext(ctx, `
		SELECT id, name, status, contact_email, plan_id, auto_refund_duplicates, settlement_provider,
		       settlement_destination, settlement_schedule, settlement_min_amount, kyc_note, monitoring_config, created_at
		  FROM merchants WHERE id=$1`, id).
		Scan(&m.ID, &m.Name, &m.Status, &m.ContactEmail, &planID, &m.AutoRefundDuplicates, &prov, &dest,
			&m.SettlementSchedule, &m.SettlementMinAmount, &m.KYCNote, &mon, &m.CreatedAt)
	if err != nil {
		return nil, err
	}
	if prov.Valid {
		m.SettlementProvider = &prov.String
	}
	if dest.Valid {
		d := dest.String
		if !admin {
			d = maskDest(d) // merchants see where money goes, but not the full number
		}
		m.SettlementDestination = &d
	}
	if plan, err := s.plans().Get(ctx, planID); err == nil {
		m.Plan = &plan
	}
	if admin {
		var cfg any
		if json.Unmarshal(mon, &cfg) == nil {
			m.MonitoringConfig = cfg
		}
	} else {
		m.KYCNote = "" // internal
	}
	return &m, nil
}

func (s *Server) getMerchant(w http.ResponseWriter, r *http.Request, merchantID string) {
	m, err := s.loadMerchant(r.Context(), merchantID, false)
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, m)
}

func (s *Server) patchMerchant(w http.ResponseWriter, r *http.Request, merchantID string) {
	var body struct {
		ContactEmail         *string `json:"contact_email"`
		AutoRefundDuplicates *bool   `json:"auto_refund_duplicates"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, 400, "invalid_json", err.Error())
		return
	}
	if body.ContactEmail != nil && (len(*body.ContactEmail) > 200 || (*body.ContactEmail != "" && !strings.Contains(*body.ContactEmail, "@"))) {
		writeErr(w, 400, "invalid_request", "contact_email must be an email address")
		return
	}
	if _, err := s.DB.ExecContext(r.Context(), `
		UPDATE merchants SET contact_email = COALESCE($2, contact_email),
		       auto_refund_duplicates = COALESCE($3, auto_refund_duplicates), updated_at = now() WHERE id=$1`,
		merchantID, body.ContactEmail, body.AutoRefundDuplicates); err != nil {
		s.serverError(w, err)
		return
	}
	s.getMerchant(w, r, merchantID)
}

// --------------------------------------------------------------- api keys --

func (s *Server) createKey(w http.ResponseWriter, r *http.Request, merchantID string) {
	var body struct {
		Name  string `json:"name"`
		Scope string `json:"scope"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, 400, "invalid_json", err.Error())
		return
	}
	if body.Scope == "" {
		body.Scope = "full"
	}
	if body.Scope != "full" && body.Scope != "read" {
		writeErr(w, 400, "invalid_request", "scope must be 'full' or 'read'")
		return
	}
	if len(body.Name) > 60 {
		writeErr(w, 400, "invalid_request", "name too long (max 60)")
		return
	}
	var n int
	s.DB.QueryRowContext(r.Context(), `SELECT count(*) FROM api_keys WHERE merchant_id=$1 AND revoked_at IS NULL`, merchantID).Scan(&n)
	if n >= 20 {
		writeErr(w, 409, "too_many_keys", "revoke an unused key first (max 20 active keys)")
		return
	}
	key, prefix, hash := newAPIKey()
	var id string
	var created time.Time
	if err := s.DB.QueryRowContext(r.Context(), `
		INSERT INTO api_keys (merchant_id, name, key_hash, key_prefix, scope) VALUES ($1,$2,$3,$4,$5)
		RETURNING id, created_at`, merchantID, body.Name, hash, prefix, body.Scope).Scan(&id, &created); err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 201, map[string]any{"id": id, "name": body.Name, "scope": body.Scope, "key_prefix": prefix,
		"created_at": created, "api_key": key}) // the key is shown exactly once
}

func (s *Server) listKeys(w http.ResponseWriter, r *http.Request, merchantID string) {
	rows, err := s.DB.QueryContext(r.Context(), `
		SELECT id, name, key_prefix, scope, created_at, last_used_at, revoked_at FROM api_keys
		 WHERE merchant_id=$1 ORDER BY created_at`, merchantID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	defer rows.Close()
	type key struct {
		ID         string     `json:"id"`
		Name       string     `json:"name"`
		Prefix     string     `json:"key_prefix"`
		Scope      string     `json:"scope"`
		CreatedAt  time.Time  `json:"created_at"`
		LastUsedAt *time.Time `json:"last_used_at"`
		RevokedAt  *time.Time `json:"revoked_at"`
	}
	out := []key{}
	for rows.Next() {
		var k key
		var lu, rv sql.NullTime
		if err := rows.Scan(&k.ID, &k.Name, &k.Prefix, &k.Scope, &k.CreatedAt, &lu, &rv); err != nil {
			s.serverError(w, err)
			return
		}
		if lu.Valid {
			k.LastUsedAt = &lu.Time
		}
		if rv.Valid {
			k.RevokedAt = &rv.Time
		}
		out = append(out, k)
	}
	writeJSON(w, 200, map[string]any{"data": out})
}

// revokeKey revokes a key but refuses to remove the merchant's last active full-access
// key, which would lock them out of their own account.
func (s *Server) revokeKey(w http.ResponseWriter, r *http.Request, merchantID string) {
	id := r.PathValue("id")
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		s.serverError(w, err)
		return
	}
	defer tx.Rollback()
	var scope string
	var revoked sql.NullTime
	err = tx.QueryRowContext(r.Context(), `SELECT scope, revoked_at FROM api_keys WHERE id::text=$1 AND merchant_id=$2 FOR UPDATE`, id, merchantID).Scan(&scope, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 404, "not_found", "api key not found")
		return
	}
	if err != nil {
		s.serverError(w, err)
		return
	}
	if revoked.Valid {
		writeJSON(w, 200, map[string]string{"status": "already_revoked"})
		return
	}
	if scope == "full" {
		var others int
		// lock the merchant's full keys so two concurrent revocations can't both pass this check
		rows, err := tx.QueryContext(r.Context(), `SELECT id FROM api_keys WHERE merchant_id=$1 AND scope='full' AND revoked_at IS NULL AND id::text <> $2 FOR UPDATE`, merchantID, id)
		if err != nil {
			s.serverError(w, err)
			return
		}
		for rows.Next() {
			others++
		}
		rows.Close()
		if others == 0 {
			writeErr(w, 409, "last_full_key", "create another full-access key before revoking the last one")
			return
		}
	}
	if _, err := tx.ExecContext(r.Context(), `UPDATE api_keys SET revoked_at = now() WHERE id::text=$1`, id); err != nil {
		s.serverError(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r.Context(), "api_key.revoked", merchantID, map[string]string{"key_id": id, "by": "merchant"})
	writeJSON(w, 200, map[string]string{"status": "revoked"})
}

// -------------------------------------------------------- plan and quotes --

func (s *Server) getPlan(w http.ResponseWriter, r *http.Request, merchantID string) {
	p, err := pricing.ForMerchant(r.Context(), s.DB, merchantID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, p)
}

// feeQuote tells a merchant exactly what a transaction would cost on their plan.
func (s *Server) feeQuote(w http.ResponseWriter, r *http.Request, merchantID string) {
	q := r.URL.Query()
	amount, err := strconv.ParseInt(q.Get("amount"), 10, 64)
	kind := q.Get("kind")
	if kind == "" {
		kind = "collection"
	}
	if err != nil || amount <= 0 || (kind != "collection" && kind != "payout" && kind != "refund") || q.Get("provider") == "" {
		writeErr(w, 400, "invalid_request", "provider, amount (minor units, > 0) and optional kind (collection|payout|refund) are required")
		return
	}
	p, err := pricing.ForMerchant(r.Context(), s.DB, merchantID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	fee := p.Quote(q.Get("provider"), kind, amount)
	net := amount - fee
	if kind != "collection" {
		net = amount + fee // outgoing: what leaves the wallet
	}
	writeJSON(w, 200, map[string]any{"plan": p.ID, "provider": q.Get("provider"), "kind": kind, "amount": amount, "fee": fee,
		"merchant_net": net, "note": map[string]string{"collection": "merchant_net is credited to the wallet", "payout": "merchant_net is debited from the wallet (amount + fee)", "refund": "merchant_net is debited from the wallet (amount + fee)"}[kind]})
}

// ---------------------------------------------------------------- refunds --

func (s *Server) createRefund(w http.ResponseWriter, r *http.Request, merchantID string) {
	key := r.Header.Get("Idempotency-Key")
	if key == "" || len(key) > 255 {
		writeErr(w, 400, "idempotency_key_required", "Idempotency-Key header (max 255 chars) is required")
		return
	}
	var req payments.RefundRequest
	if r.ContentLength != 0 {
		if err := decode(r, &req); err != nil {
			writeErr(w, 400, "invalid_json", err.Error())
			return
		}
	}
	res, err := s.Payments.Refund(r.Context(), merchantID, r.PathValue("id"), key, req)
	s.writeCreateResult(w, res, err)
}

func (s *Server) listRefunds(w http.ResponseWriter, r *http.Request, merchantID string) {
	rs, err := s.Payments.Refunds(r.Context(), merchantID, r.PathValue("id"))
	if errors.Is(err, payments.ErrNotFound) {
		writeErr(w, 404, "not_found", "payment not found")
		return
	}
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"data": rs})
}

// ------------------------------------------------------------ admin: merchants

var merchantIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,39}$`)

func (s *Server) createMerchant(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		PlanID       string `json:"plan_id"`
		Status       string `json:"status"` // default active; use pending_kyc to onboard before approval
		ContactEmail string `json:"contact_email"`
	}
	if err := decode(r, &body); err != nil || !merchantIDRe.MatchString(body.ID) || body.Name == "" {
		writeErr(w, 400, "invalid_request", "id must match "+merchantIDRe.String()+" and name is required")
		return
	}
	if body.Status == "" {
		body.Status = "active"
	}
	if body.Status != "active" && body.Status != "pending_kyc" {
		writeErr(w, 400, "invalid_request", "status must be 'active' or 'pending_kyc'")
		return
	}
	if body.PlanID == "" {
		body.PlanID = "standard"
	}
	if p, err := s.plans().Get(r.Context(), body.PlanID); err != nil || !p.Active {
		writeErr(w, 400, "invalid_request", "unknown or inactive plan_id")
		return
	}
	key, prefix, hash := newAPIKey()
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		s.serverError(w, err)
		return
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(r.Context(), `INSERT INTO merchants (id, name, status, plan_id, contact_email) VALUES ($1,$2,$3,$4,$5)`,
		body.ID, body.Name, body.Status, body.PlanID, body.ContactEmail); err != nil {
		if strings.Contains(err.Error(), "duplicate key") {
			writeErr(w, 409, "exists", "merchant already exists")
			return
		}
		s.serverError(w, err)
		return
	}
	if _, err := tx.ExecContext(r.Context(), `INSERT INTO api_keys (merchant_id, name, key_hash, key_prefix, scope) VALUES ($1,'default',$2,$3,'full')`,
		body.ID, hash, prefix); err != nil {
		s.serverError(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r.Context(), "merchant.created", body.ID, map[string]string{"plan": body.PlanID, "status": body.Status})
	writeJSON(w, 201, map[string]string{"id": body.ID, "name": body.Name, "status": body.Status, "plan_id": body.PlanID, "api_key": key})
}

func (s *Server) listMerchants(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rows, err := s.DB.QueryContext(r.Context(), `
		SELECT id, name, status, plan_id, created_at FROM merchants
		 WHERE ($1 = '' OR status=$1) AND id > $2 ORDER BY id LIMIT $3`, q.Get("status"), q.Get("cursor"), limitParam(r)+1)
	if err != nil {
		s.serverError(w, err)
		return
	}
	defer rows.Close()
	type row struct {
		ID        string    `json:"id"`
		Name      string    `json:"name"`
		Status    string    `json:"status"`
		PlanID    string    `json:"plan_id"`
		CreatedAt time.Time `json:"created_at"`
	}
	out := []row{}
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.ID, &x.Name, &x.Status, &x.PlanID, &x.CreatedAt); err != nil {
			s.serverError(w, err)
			return
		}
		out = append(out, x)
	}
	next, limit := "", limitParam(r)
	if len(out) > limit {
		out = out[:limit]
		next = out[len(out)-1].ID
	}
	writeJSON(w, 200, map[string]any{"data": out, "next_cursor": next})
}

func (s *Server) adminGetMerchant(w http.ResponseWriter, r *http.Request) {
	m, err := s.loadMerchant(r.Context(), r.PathValue("id"), true)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 404, "not_found", "merchant not found")
		return
	}
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, m)
}

func (s *Server) adminPatchMerchant(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Name                  *string         `json:"name"`
		Status                *string         `json:"status"`
		KYCNote               *string         `json:"kyc_note"`
		PlanID                *string         `json:"plan_id"`
		ContactEmail          *string         `json:"contact_email"`
		AutoRefundDuplicates  *bool           `json:"auto_refund_duplicates"`
		SettlementProvider    *string         `json:"settlement_provider"`
		SettlementDestination *string         `json:"settlement_destination"`
		SettlementSchedule    *string         `json:"settlement_schedule"`
		SettlementMinAmount   *int64          `json:"settlement_min_amount"`
		MonitoringConfig      json.RawMessage `json:"monitoring_config"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, 400, "invalid_json", err.Error())
		return
	}
	bad := func(msg string) { writeErr(w, 400, "invalid_request", msg) }
	if body.Status != nil {
		switch *body.Status {
		case "pending_kyc", "active", "suspended", "closed":
		default:
			bad("status must be pending_kyc, active, suspended or closed")
			return
		}
	}
	if body.PlanID != nil {
		if p, err := s.plans().Get(r.Context(), *body.PlanID); err != nil || !p.Active {
			bad("unknown or inactive plan_id")
			return
		}
	}
	if body.SettlementSchedule != nil && *body.SettlementSchedule != "manual" && *body.SettlementSchedule != "daily" {
		bad("settlement_schedule must be manual or daily")
		return
	}
	if body.SettlementMinAmount != nil && *body.SettlementMinAmount < 0 {
		bad("settlement_min_amount must be >= 0")
		return
	}
	if len(body.MonitoringConfig) > 0 {
		if _, err := monitoring.Merge(monitoring.Defaults(), body.MonitoringConfig); err != nil {
			bad(err.Error())
			return
		}
	}

	// Settlement destination must be a payable destination on a real provider.
	cur, err := s.loadMerchant(r.Context(), id, true)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 404, "not_found", "merchant not found")
		return
	}
	if err != nil {
		s.serverError(w, err)
		return
	}
	prov, dest, sched := deref(cur.SettlementProvider), deref(cur.SettlementDestination), cur.SettlementSchedule
	if body.SettlementProvider != nil {
		prov = *body.SettlementProvider
	}
	if body.SettlementDestination != nil {
		dest = *body.SettlementDestination
	}
	if body.SettlementSchedule != nil {
		sched = *body.SettlementSchedule
	}
	if (body.SettlementProvider != nil || body.SettlementDestination != nil || sched == "daily") && (prov != "" || dest != "") {
		p, ok := s.Providers[prov]
		if !ok {
			bad("settlement_provider is not a known provider")
			return
		}
		if err := p.Validate("payout", 100, dest); err != nil {
			bad("settlement_destination: " + err.Error())
			return
		}
	}
	if sched == "daily" && (prov == "" || dest == "") {
		bad("a daily schedule needs settlement_provider and settlement_destination")
		return
	}

	var mon any
	if len(body.MonitoringConfig) > 0 {
		mon = []byte(body.MonitoringConfig)
	}
	res, err := s.DB.ExecContext(r.Context(), `
		UPDATE merchants SET name = COALESCE($2,name), status = COALESCE($3,status), kyc_note = COALESCE($4,kyc_note),
		       plan_id = COALESCE($5,plan_id), contact_email = COALESCE($6,contact_email),
		       auto_refund_duplicates = COALESCE($7,auto_refund_duplicates),
		       settlement_provider = COALESCE(NULLIF($8,''),settlement_provider),
		       settlement_destination = COALESCE(NULLIF($9,''),settlement_destination),
		       settlement_schedule = COALESCE($10,settlement_schedule),
		       settlement_min_amount = COALESCE($11,settlement_min_amount),
		       monitoring_config = COALESCE($12::jsonb, monitoring_config), updated_at = now()
		 WHERE id=$1`,
		id, body.Name, body.Status, body.KYCNote, body.PlanID, body.ContactEmail, body.AutoRefundDuplicates,
		nilIfNil(body.SettlementProvider), nilIfNil(body.SettlementDestination), body.SettlementSchedule,
		body.SettlementMinAmount, mon)
	if err != nil {
		s.serverError(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, 404, "not_found", "merchant not found")
		return
	}
	changed := map[string]any{}
	raw, _ := json.Marshal(body)
	json.Unmarshal(raw, &changed)
	for k, v := range changed {
		if v == nil {
			delete(changed, k)
		}
	}
	if _, ok := changed["settlement_destination"]; ok {
		changed["settlement_destination"] = maskDest(dest) // the audit log is not a place for full account numbers
	}
	s.audit(r.Context(), "merchant.updated", id, map[string]any{"changed": changed, "was_status": cur.Status, "was_plan": func() string {
		if cur.Plan != nil {
			return cur.Plan.ID
		}
		return ""
	}()})
	m, _ := s.loadMerchant(r.Context(), id, true)
	writeJSON(w, 200, m)
}

func nilIfNil(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ---------------------------------------------------------- admin: plans etc

func (s *Server) listPlans(w http.ResponseWriter, r *http.Request) {
	ps, err := s.plans().List(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"data": ps})
}

func (s *Server) putPlan(w http.ResponseWriter, r *http.Request) {
	var p pricing.Plan
	if err := decode(r, &p); err != nil {
		writeErr(w, 400, "invalid_json", err.Error())
		return
	}
	p.ID = r.PathValue("id")
	if p.Currency != "" && p.Currency != s.Cfg.Currency {
		writeErr(w, 400, "invalid_request", "plan currency must be "+s.Cfg.Currency)
		return
	}
	if err := s.plans().Save(r.Context(), p); err != nil {
		if errors.Is(err, pricing.ErrInvalidPlan) {
			writeErr(w, 400, "invalid_plan", err.Error())
			return
		}
		s.serverError(w, err)
		return
	}
	s.audit(r.Context(), "plan.saved", "", map[string]any{"plan": p.ID, "monthly_fee": p.MonthlyFee, "rules": len(p.Rules)})
	writeJSON(w, 200, p)
}

func (s *Server) auditLog(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rows, err := s.DB.QueryContext(r.Context(), `
		SELECT id, at, actor, action, COALESCE(merchant_id,''), detail FROM audit_log
		 WHERE ($1 = '' OR merchant_id=$1) ORDER BY id DESC LIMIT $2`, q.Get("merchant_id"), limitParam(r))
	if err != nil {
		s.serverError(w, err)
		return
	}
	defer rows.Close()
	type row struct {
		ID         int64           `json:"id"`
		At         time.Time       `json:"at"`
		Actor      string          `json:"actor"`
		Action     string          `json:"action"`
		MerchantID string          `json:"merchant_id,omitempty"`
		Detail     json.RawMessage `json:"detail"`
	}
	out := []row{}
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.ID, &x.At, &x.Actor, &x.Action, &x.MerchantID, &x.Detail); err != nil {
			s.serverError(w, err)
			return
		}
		out = append(out, x)
	}
	writeJSON(w, 200, map[string]any{"data": out})
}

// voidPayment is an administrative correction: it reverses a settled collection in the
// ledger WITHOUT sending money to the customer (use a refund for that). It is audited.
func (s *Server) voidPayment(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reason string `json:"reason"`
	}
	_ = decode(r, &body)
	if strings.TrimSpace(body.Reason) == "" {
		writeErr(w, 400, "invalid_request", "a reason is required for a void")
		return
	}
	p, err := s.Payments.Reverse(r.Context(), "", r.PathValue("id"), body.Reason)
	switch {
	case err == nil:
		s.audit(r.Context(), "payment.voided", p.MerchantID, map[string]string{"payment_id": p.ID, "reason": body.Reason})
		writeJSON(w, 200, p)
	case errors.Is(err, payments.ErrNotFound):
		writeErr(w, 404, "not_found", "payment not found")
	case errors.Is(err, payments.ErrNotReversible):
		writeErr(w, 409, "not_reversible", err.Error())
	default:
		s.writeCreateResult(w, nil, err)
	}
}
