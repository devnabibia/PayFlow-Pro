package api

import (
	"database/sql"
	"net/http"
	"strconv"
	"time"
)

type merchantNotification struct {
	ID        int64      `json:"id"`
	Type      string     `json:"type"`
	Title     string     `json:"title"`
	Body      string     `json:"body"`
	CreatedAt time.Time  `json:"created_at"`
	ReadAt    *time.Time `json:"read_at,omitempty"`
}

func (s *Server) listNotifications(w http.ResponseWriter, r *http.Request, merchantID string) {
	q := r.URL.Query()
	limit := limitParam(r)
	rows, err := s.DB.QueryContext(r.Context(), `
		SELECT id, type, title, body, created_at, read_at
		  FROM merchant_notifications
		 WHERE merchant_id=$1 AND ($2 <> 'true' OR read_at IS NULL)
		 ORDER BY created_at DESC, id DESC LIMIT $3`, merchantID, q.Get("unread"), limit)
	if err != nil {
		s.serverError(w, err)
		return
	}
	defer rows.Close()
	out := []merchantNotification{}
	for rows.Next() {
		var n merchantNotification
		var readAt sql.NullTime
		if err := rows.Scan(&n.ID, &n.Type, &n.Title, &n.Body, &n.CreatedAt, &readAt); err != nil {
			s.serverError(w, err)
			return
		}
		if readAt.Valid {
			n.ReadAt = &readAt.Time
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		s.serverError(w, err)
		return
	}
	var unread int
	if err := s.DB.QueryRowContext(r.Context(), `SELECT count(*) FROM merchant_notifications WHERE merchant_id=$1 AND read_at IS NULL`, merchantID).Scan(&unread); err != nil {
		s.serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out, "unread_count": unread})
}

func (s *Server) markNotificationRead(w http.ResponseWriter, r *http.Request, merchantID string) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid_request", "notification id is invalid")
		return
	}
	res, err := s.DB.ExecContext(r.Context(), `
		UPDATE merchant_notifications SET read_at=COALESCE(read_at,now())
		 WHERE id=$1 AND merchant_id=$2`, id, merchantID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		writeErr(w, http.StatusNotFound, "not_found", "notification not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "read": true})
}

func (s *Server) markAllNotificationsRead(w http.ResponseWriter, r *http.Request, merchantID string) {
	res, err := s.DB.ExecContext(r.Context(), `
		UPDATE merchant_notifications SET read_at=now()
		 WHERE merchant_id=$1 AND read_at IS NULL`, merchantID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	n, _ := res.RowsAffected()
	writeJSON(w, http.StatusOK, map[string]any{"marked_read": n})
}
