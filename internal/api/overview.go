package api

import "net/http"

// adminOverview returns platform-wide counts directly from PostgreSQL. It avoids
// deriving totals from the paginated merchant list in the operator browser.
func (s *Server) adminOverview(w http.ResponseWriter, r *http.Request) {
	var total, active, pending, suspended, closed int64
	err := s.DB.QueryRowContext(r.Context(), `
		SELECT count(*),
		       count(*) FILTER (WHERE status = 'active'),
		       count(*) FILTER (WHERE status = 'pending_kyc'),
		       count(*) FILTER (WHERE status = 'suspended'),
		       count(*) FILTER (WHERE status = 'closed')
		  FROM merchants
	`).Scan(&total, &active, &pending, &suspended, &closed)
	if err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{
		"total_merchants":       total,
		"active_merchants":      active,
		"pending_kyc_merchants": pending,
		"suspended_merchants":   suspended,
		"closed_merchants":      closed,
	})
}
