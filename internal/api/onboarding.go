package api

import (
	"database/sql"
	"net/http"
	"net/mail"
	"strings"
	"time"
)

type onboardingPlan struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Currency    string `json:"currency"`
	MonthlyFee  int64  `json:"monthly_fee"`
}

func (s *Server) onboardingPlans(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.QueryContext(r.Context(), `
		SELECT id, name, description, currency, monthly_fee
		  FROM fee_plans WHERE active=true ORDER BY monthly_fee, name
	`)
	if err != nil {
		s.serverError(w, err)
		return
	}
	defer rows.Close()
	plans := make([]onboardingPlan, 0)
	for rows.Next() {
		var p onboardingPlan
		if err := rows.Scan(&p.ID, &p.Name, &p.Description, &p.Currency, &p.MonthlyFee); err != nil {
			s.serverError(w, err)
			return
		}
		plans = append(plans, p)
	}
	if err := rows.Err(); err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": plans})
}

func (s *Server) submitOnboardingApplication(w http.ResponseWriter, r *http.Request) {
	var body struct {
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
		CompanyURL    string `json:"company_url"` // honeypot; real visitors leave it empty
	}
	if err := decode(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	// Silently accept honeypot submissions without creating records.
	if strings.TrimSpace(body.CompanyURL) != "" {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "received"})
		return
	}
	trim := func(v string) string { return strings.TrimSpace(v) }
	body.BusinessName, body.ContactName = trim(body.BusinessName), trim(body.ContactName)
	body.ContactEmail, body.Phone = trim(body.ContactEmail), trim(body.Phone)
	body.Country, body.Website = trim(body.Country), trim(body.Website)
	body.BusinessType, body.MonthlyVolume = trim(body.BusinessType), trim(body.MonthlyVolume)
	body.PlanID, body.Notes = trim(body.PlanID), trim(body.Notes)
	if len(body.BusinessName) < 2 || len(body.BusinessName) > 120 ||
		len(body.ContactName) < 2 || len(body.ContactName) > 120 ||
		len(body.ContactEmail) > 200 || len(body.Phone) < 7 || len(body.Phone) > 32 ||
		len(body.Country) < 2 || len(body.Country) > 80 ||
		len(body.Website) > 200 || len(body.BusinessType) < 2 || len(body.BusinessType) > 80 ||
		len(body.MonthlyVolume) == 0 || len(body.MonthlyVolume) > 40 || len(body.Notes) > 1000 {
		writeErr(w, http.StatusBadRequest, "invalid_request", "please check the required fields and their length")
		return
	}
	addr, err := mail.ParseAddress(body.ContactEmail)
	if err != nil || addr.Address != body.ContactEmail {
		writeErr(w, http.StatusBadRequest, "invalid_request", "contact_email must be a valid email address")
		return
	}
	switch body.MonthlyVolume {
	case "under_100k", "100k_500k", "500k_2m", "2m_10m", "over_10m", "not_sure":
	default:
		writeErr(w, http.StatusBadRequest, "invalid_request", "choose a valid monthly volume range")
		return
	}
	if body.Country == "" {
		body.Country = "Kenya"
	}
	var plan onboardingPlan
	err = s.DB.QueryRowContext(r.Context(), `
		SELECT id, name, description, currency, monthly_fee
		  FROM fee_plans WHERE id=$1 AND active=true
	`, body.PlanID).Scan(&plan.ID, &plan.Name, &plan.Description, &plan.Currency, &plan.MonthlyFee)
	if err == sql.ErrNoRows {
		writeErr(w, http.StatusBadRequest, "invalid_request", "selected plan is unavailable")
		return
	}
	if err != nil {
		s.serverError(w, err)
		return
	}
	var id string
	var created time.Time
	err = s.DB.QueryRowContext(r.Context(), `
		INSERT INTO merchant_applications
		    (business_name, contact_name, contact_email, phone, country, website,
		     business_type, monthly_volume, plan_id, notes)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		RETURNING id, created_at
	`, body.BusinessName, body.ContactName, body.ContactEmail, body.Phone, body.Country,
		body.Website, body.BusinessType, body.MonthlyVolume, body.PlanID, body.Notes).Scan(&id, &created)
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r.Context(), "merchant.application.submitted", "", map[string]string{
		"application_id": id, "business_name": body.BusinessName, "plan_id": body.PlanID,
	})
	writeJSON(w, http.StatusCreated, map[string]any{
		"status": "submitted", "application_id": id, "submitted_at": created,
		"message": "Your application has been received. Our team will review it before account activation.",
	})
}
