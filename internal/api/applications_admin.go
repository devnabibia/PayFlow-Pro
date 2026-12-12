package api

import (
	"database/sql"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

type merchantApplication struct {
	ID            string `json:"id"`
	BusinessName  string `json:"business_name"`
	ContactName   string `json:"contact_name"`
	ContactEmail  string `json:"contact_email"`
	Phone         string `json:"phone"`
	Country       string `json:"country"`
	Website       string `json:"website"`
	BusinessType  string `json:"business_type"`
	MonthlyVolume string `json:"monthly_volume"`
	PlanID        string `json:"plan_id"`
	Notes         string `json:"notes"`
	Status        string `json:"status"`
	ReviewNote    string `json:"review_note"`
	CreatedAt     string `json:"created_at"`
}

func (s *Server) listApplications(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	switch status {
	case "", "submitted", "reviewing", "approved", "rejected":
	default:
		writeErr(w, 400, "invalid_request", "invalid application status filter")
		return
	}

	rows, err := s.DB.QueryContext(r.Context(),
		"SELECT id::text, business_name, contact_name, contact_email, phone, country, website, business_type, monthly_volume, plan_id, notes, status, review_note, created_at::text FROM merchant_applications WHERE ($1 = '' OR status=$1) ORDER BY created_at DESC LIMIT $2",
		status, limitParam(r))
	if err != nil {
		s.serverError(w, err)
		return
	}
	defer rows.Close()

	out := make([]merchantApplication, 0)
	for rows.Next() {
		var a merchantApplication
		if err := rows.Scan(&a.ID, &a.BusinessName, &a.ContactName, &a.ContactEmail, &a.Phone,
			&a.Country, &a.Website, &a.BusinessType, &a.MonthlyVolume, &a.PlanID, &a.Notes,
			&a.Status, &a.ReviewNote, &a.CreatedAt); err != nil {
			s.serverError(w, err)
			return
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"data": out})
}

func (s *Server) updateApplication(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Status     string `json:"status"`
		ReviewNote string `json:"review_note"`
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, 400, "invalid_json", err.Error())
		return
	}
	if body.Status != "reviewing" && body.Status != "rejected" {
		writeErr(w, 400, "invalid_request", "status must be reviewing or rejected; use approve endpoint to create an account")
		return
	}
	if len(body.ReviewNote) > 1000 {
		writeErr(w, 400, "invalid_request", "review_note is too long")
		return
	}

	res, err := s.DB.ExecContext(r.Context(),
		"UPDATE merchant_applications SET status=$2, review_note=$3, reviewed_at=CASE WHEN $2='rejected' THEN now() ELSE reviewed_at END, updated_at=now() WHERE id::text=$1 AND status IN ('submitted','reviewing')",
		r.PathValue("id"), body.Status, strings.TrimSpace(body.ReviewNote))
	if err != nil {
		s.serverError(w, err)
		return
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		writeErr(w, 404, "not_found", "open application not found")
		return
	}
	s.audit(r.Context(), "merchant.application."+body.Status, "", map[string]string{"application_id": r.PathValue("id")})
	writeJSON(w, 200, map[string]string{"status": body.Status})
}

var merchantSlugRe = regexp.MustCompile("[^a-z0-9]+")

func (s *Server) approveApplication(w http.ResponseWriter, r *http.Request) {
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		s.serverError(w, err)
		return
	}
	defer tx.Rollback()

	var appID, name, email, planID string
	err = tx.QueryRowContext(r.Context(),
		"SELECT id::text, business_name, contact_email, plan_id FROM merchant_applications WHERE id::text=$1 AND status IN ('submitted','reviewing') FOR UPDATE",
		r.PathValue("id")).Scan(&appID, &name, &email, &planID)
	if err == sql.ErrNoRows {
		writeErr(w, 404, "not_found", "open application not found")
		return
	}
	if err != nil {
		s.serverError(w, err)
		return
	}

	slug := strings.Trim(merchantSlugRe.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if len(slug) > 24 {
		slug = strings.Trim(slug[:24], "-")
	}
	if slug == "" {
		slug = "merchant"
	}
	compact := strings.ReplaceAll(appID, "-", "")
	merchantID := fmt.Sprintf("%s-%s", slug, compact[:8])
	key, prefix, hash := newAPIKey()

	if _, err = tx.ExecContext(r.Context(),
		"INSERT INTO merchants (id, name, status, plan_id, contact_email) VALUES ($1, $2, 'pending_kyc', $3, $4)",
		merchantID, name, planID, email); err != nil {
		s.serverError(w, err)
		return
	}
	if _, err = tx.ExecContext(r.Context(),
		"INSERT INTO api_keys (merchant_id, name, key_hash, key_prefix, scope) VALUES ($1, 'initial', $2, $3, 'full')",
		merchantID, hash, prefix); err != nil {
		s.serverError(w, err)
		return
	}
	if _, err = tx.ExecContext(r.Context(),
		"UPDATE merchant_applications SET status='approved', reviewed_at=now(), review_note='Approved; merchant account created pending KYC activation.', updated_at=now() WHERE id::text=$1",
		appID); err != nil {
		s.serverError(w, err)
		return
	}
	if err = tx.Commit(); err != nil {
		s.serverError(w, err)
		return
	}

	s.audit(r.Context(), "merchant.application.approved", merchantID, map[string]string{"application_id": appID})
	writeJSON(w, 201, map[string]string{
		"status": "approved", "application_id": appID, "merchant_id": merchantID,
		"merchant_status": "pending_kyc", "api_key": key,
		"message": "Merchant account created. Complete KYC checks and activate the merchant before API transactions are enabled.",
	})
}
