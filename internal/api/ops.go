package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/example/payflow/internal/billing"
	"github.com/example/payflow/internal/reports"
)

// opsRoutes registers reports, settlements, monitoring alerts and invoices.
func (s *Server) opsRoutes(mux *http.ServeMux) {
	mux.Handle("GET /v1/reports/settlement", s.merchant(s.settlementReport))
	mux.Handle("GET /v1/reports/transactions.csv", s.merchant(s.transactionsCSV))
	mux.Handle("GET /v1/settlements", s.merchant(s.listSettlements))
	mux.Handle("GET /v1/alerts", s.merchant(s.merchantAlerts))
	mux.Handle("GET /v1/notifications", s.merchant(s.listNotifications))
	mux.Handle("PATCH /v1/notifications/{id}/read", s.merchant(s.markNotificationRead))
	mux.Handle("POST /v1/notifications/read-all", s.merchant(s.markAllNotificationsRead))
	mux.Handle("GET /v1/invoices", s.merchant(s.listInvoices))
	mux.Handle("GET /v1/invoices/{id}", s.merchant(s.getInvoice))

	mux.Handle("GET /admin/reports/platform", s.admin(s.platformReport))
	mux.Handle("POST /admin/settlements/run", s.admin(s.runSettlements))
	mux.Handle("GET /admin/alerts", s.admin(s.adminAlerts))
	mux.Handle("POST /admin/alerts/{id}/ack", s.admin(s.alertAction("acknowledged")))
	mux.Handle("POST /admin/alerts/{id}/resolve", s.admin(s.alertAction("resolved")))
	mux.Handle("GET /admin/invoices", s.admin(s.listAdminInvoices))
	mux.Handle("POST /admin/billing/run", s.admin(s.runBilling))
	mux.Handle("POST /admin/invoices/{id}/void", s.admin(s.voidInvoice))
}

// --------------------------------------------------------------- reports --

func (s *Server) settlementReport(w http.ResponseWriter, r *http.Request, merchantID string) {
	q := r.URL.Query()
	from, to, err := reports.ParseRange(q.Get("from"), q.Get("to"), time.Now())
	if err != nil {
		writeErr(w, 400, "invalid_request", err.Error())
		return
	}
	cur := q.Get("currency")
	if cur == "" {
		cur = s.Cfg.Currency
	}
	rep, err := reports.Settlement(r.Context(), s.DB, merchantID, cur, from, to)
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, rep)
}

func (s *Server) transactionsCSV(w http.ResponseWriter, r *http.Request, merchantID string) {
	q := r.URL.Query()
	from, to, err := reports.ParseRange(q.Get("from"), q.Get("to"), time.Now())
	if err != nil {
		writeErr(w, 400, "invalid_request", err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="transactions-`+from.In(reports.Location).Format("20060102")+`.csv"`)
	if err := reports.WriteTransactionsCSV(r.Context(), s.DB, w, merchantID, from, to); err != nil {
		s.Log.Error("csv export failed", "err", err) // headers are already sent; nothing more we can tell the client
	}
}

func (s *Server) platformReport(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, to, err := reports.ParseRange(q.Get("from"), q.Get("to"), time.Now())
	if err != nil {
		writeErr(w, 400, "invalid_request", err.Error())
		return
	}
	rep, err := reports.Platform(r.Context(), s.DB, s.Cfg.Currency, from, to)
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, rep)
}

// ----------------------------------------------------------- settlements --

func (s *Server) listSettlements(w http.ResponseWriter, r *http.Request, merchantID string) {
	out, err := s.Payments.Settlements(r.Context(), merchantID, limitParam(r))
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"data": out})
}

// runSettlements lets an operator trigger settlement now (the scheduled job does the same).
func (s *Server) runSettlements(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	day := time.Now().In(reports.Location)
	if v := q.Get("date"); v != "" {
		d, err := time.ParseInLocation("2006-01-02", v, reports.Location)
		if err != nil {
			writeErr(w, 400, "invalid_request", "date must be YYYY-MM-DD")
			return
		}
		day = d
	}
	if m := q.Get("merchant_id"); m != "" {
		p, err := s.Payments.RunSettlement(r.Context(), m, day)
		if err != nil {
			s.serverError(w, err)
			return
		}
		s.audit(r.Context(), "settlement.run", m, map[string]any{"date": day.Format("2006-01-02"), "created": p != nil})
		writeJSON(w, 200, map[string]any{"created": p != nil, "payment": p})
		return
	}
	n, err := s.Payments.RunAllSettlements(r.Context(), day)
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r.Context(), "settlement.run_all", "", map[string]any{"date": day.Format("2006-01-02"), "created": n})
	writeJSON(w, 200, map[string]int{"created": n})
}

// ---------------------------------------------------------------- alerts --

type alertRow struct {
	ID         int64      `json:"id"`
	MerchantID string     `json:"merchant_id,omitempty"`
	Rule       string     `json:"rule"`
	Severity   string     `json:"severity"`
	Visibility string     `json:"visibility,omitempty"`
	Action     string     `json:"action"`
	Status     string     `json:"status"`
	PaymentID  *string    `json:"payment_id,omitempty"`
	Subject    string     `json:"subject"`
	Detail     string     `json:"detail"`
	Note       string     `json:"note,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	ResolvedAt *time.Time `json:"resolved_at,omitempty"`
}

func (s *Server) queryAlerts(r *http.Request, merchantID string, merchantOnly bool) ([]alertRow, error) {
	q := r.URL.Query()
	rows, err := s.DB.QueryContext(r.Context(), `
		SELECT id, merchant_id, rule, severity, visibility, action, status, payment_id::text, subject, detail, note, created_at, resolved_at
		  FROM monitoring_alerts
		 WHERE ($1 = '' OR merchant_id=$1) AND ($2 = '' OR status=$2) AND ($3 = '' OR rule=$3)
		   AND (NOT $4 OR visibility='merchant')
		 ORDER BY id DESC LIMIT $5`, merchantID, q.Get("status"), q.Get("rule"), merchantOnly, limitParam(r))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []alertRow{}
	for rows.Next() {
		var a alertRow
		var pid sql.NullString
		var res sql.NullTime
		if err := rows.Scan(&a.ID, &a.MerchantID, &a.Rule, &a.Severity, &a.Visibility, &a.Action, &a.Status, &pid, &a.Subject, &a.Detail, &a.Note, &a.CreatedAt, &res); err != nil {
			return nil, err
		}
		if pid.Valid {
			a.PaymentID = &pid.String
		}
		if res.Valid {
			a.ResolvedAt = &res.Time
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// merchantAlerts shows a merchant only the operational alerts. Alerts about their
// customers' behaviour stay internal (see package monitoring).
func (s *Server) merchantAlerts(w http.ResponseWriter, r *http.Request, merchantID string) {
	as, err := s.queryAlerts(r, merchantID, true)
	if err != nil {
		s.serverError(w, err)
		return
	}
	for i := range as {
		as[i].Visibility, as[i].MerchantID = "", ""
	}
	writeJSON(w, 200, map[string]any{"data": as})
}

func (s *Server) adminAlerts(w http.ResponseWriter, r *http.Request) {
	as, err := s.queryAlerts(r, r.URL.Query().Get("merchant_id"), false)
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"data": as})
}

func (s *Server) alertAction(to string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Note string `json:"note"`
		}
		_ = decode(r, &body)
		if to == "resolved" && body.Note == "" {
			writeErr(w, 400, "invalid_request", "a note is required to resolve an alert")
			return
		}
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		var merchant string
		err := s.DB.QueryRowContext(r.Context(), `
			UPDATE monitoring_alerts SET status=$2, note = CASE WHEN $3 = '' THEN note ELSE $3 END,
			       resolved_at = CASE WHEN $2='resolved' THEN now() ELSE resolved_at END
			 WHERE id=$1 AND status <> 'resolved' RETURNING merchant_id`, id, to, body.Note).Scan(&merchant)
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, 404, "not_found", "alert not found or already resolved")
			return
		}
		if err != nil {
			s.serverError(w, err)
			return
		}
		s.audit(r.Context(), "alert."+to, merchant, map[string]any{"alert_id": id, "note": body.Note})
		writeJSON(w, 200, map[string]any{"id": id, "status": to})
	}
}

// -------------------------------------------------------------- invoices --

func (s *Server) listInvoices(w http.ResponseWriter, r *http.Request, merchantID string) {
	out, err := billing.List(r.Context(), s.DB, merchantID, limitParam(r))
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"data": out})
}

func (s *Server) getInvoice(w http.ResponseWriter, r *http.Request, merchantID string) {
	inv, err := billing.Get(r.Context(), s.DB, merchantID, r.PathValue("id"))
	if err != nil {
		s.serverError(w, err)
		return
	}
	if inv == nil {
		writeErr(w, 404, "not_found", "invoice not found")
		return
	}
	writeJSON(w, 200, inv)
}

// listAdminInvoices exposes subscription invoice status to platform operators.
func (s *Server) listAdminInvoices(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rows, err := s.DB.QueryContext(r.Context(), `
		SELECT id::text, merchant_id, period, plan_id, currency, subscription_fee,
		       transaction_fees, status, attempts, issued_at, paid_at
		  FROM invoices
		 WHERE ($1 = '' OR period = $1) AND ($2 = '' OR status = $2)
		 ORDER BY issued_at DESC, merchant_id
		 LIMIT $3`, q.Get("period"), q.Get("status"), limitParam(r))
	if err != nil {
		s.serverError(w, err)
		return
	}
	defer rows.Close()
	type invoiceRow struct {
		ID              string     `json:"id"`
		MerchantID      string     `json:"merchant_id"`
		Period          string     `json:"period"`
		PlanID          string     `json:"plan_id"`
		Currency        string     `json:"currency"`
		SubscriptionFee int64      `json:"subscription_fee"`
		TransactionFees int64      `json:"transaction_fees"`
		Status          string     `json:"status"`
		Attempts        int        `json:"attempts"`
		IssuedAt        time.Time  `json:"issued_at"`
		PaidAt          *time.Time `json:"paid_at,omitempty"`
	}
	out := []invoiceRow{}
	for rows.Next() {
		var x invoiceRow
		var paid sql.NullTime
		if err := rows.Scan(&x.ID, &x.MerchantID, &x.Period, &x.PlanID, &x.Currency,
			&x.SubscriptionFee, &x.TransactionFees, &x.Status, &x.Attempts, &x.IssuedAt, &paid); err != nil {
			s.serverError(w, err)
			return
		}
		if paid.Valid {
			x.PaidAt = &paid.Time
		}
		out = append(out, x)
	}
	if err := rows.Err(); err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"data": out})
}

func (s *Server) runBilling(w http.ResponseWriter, r *http.Request) {
	period := r.URL.Query().Get("period")
	if period == "" {
		period = billing.PreviousPeriod(time.Now())
	}
	res, err := billing.Run(r.Context(), s.DB, s.Log, period, s.Cfg.Currency)
	if err != nil {
		writeErr(w, 400, "invalid_request", err.Error())
		return
	}
	s.audit(r.Context(), "billing.run", "", res)
	writeJSON(w, 200, res)
}

func (s *Server) voidInvoice(w http.ResponseWriter, r *http.Request) {
	ok, err := billing.Void(r.Context(), s.DB, r.PathValue("id"))
	if err != nil {
		s.serverError(w, err)
		return
	}
	if !ok {
		writeErr(w, 404, "not_found", "no open invoice with that id")
		return
	}
	b, _ := json.Marshal(map[string]string{"invoice": r.PathValue("id")})
	s.DB.ExecContext(r.Context(), `INSERT INTO audit_log (actor, action, detail) VALUES ('admin','invoice.voided',$1)`, b)
	writeJSON(w, 200, map[string]string{"status": "void"})
}
