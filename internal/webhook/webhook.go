// Package webhook implements reliable, signed webhook delivery using the
// transactional-outbox pattern.
//
//   - Enqueue is called inside the same DB transaction as the state change, so an
//     event exists if and only if the change committed (no lost or phantom events).
//   - The Dispatcher claims due deliveries with FOR UPDATE SKIP LOCKED plus a lease,
//     so many workers can run, and a crashed worker's deliveries become due again
//     when the lease expires. Delivery is therefore at-least-once; receivers dedupe
//     on the event id (X-PayFlow-Event-Id).
//   - Failures retry with exponential backoff + jitter, then become "dead" after
//     MaxAttempts and can be re-queued by hand.
package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Sign returns the hex HMAC-SHA256 of "<timestamp>.<body>".
func Sign(secret string, ts int64, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(strconv.FormatInt(ts, 10)))
	m.Write([]byte("."))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// SignatureHeader formats the X-PayFlow-Signature header value.
func SignatureHeader(secret string, ts int64, body []byte) string {
	return fmt.Sprintf("t=%d,v1=%s", ts, Sign(secret, ts, body))
}

// Verify is what a merchant runs on receipt. It rejects stale timestamps to stop replays.
func Verify(secret, header string, body []byte, tolerance time.Duration, now time.Time) error {
	var ts int64
	var sig string
	for _, part := range strings.Split(header, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch k {
		case "t":
			ts, _ = strconv.ParseInt(v, 10, 64)
		case "v1":
			sig = v
		}
	}
	if ts == 0 || sig == "" {
		return errors.New("malformed signature header")
	}
	if d := now.Sub(time.Unix(ts, 0)); d > tolerance || d < -tolerance {
		return errors.New("timestamp outside tolerance")
	}
	if !hmac.Equal([]byte(sig), []byte(Sign(secret, ts, body))) {
		return errors.New("signature mismatch")
	}
	return nil
}

// Backoff returns the delay before retry number `attempt` (1-based): 5s * 2^(n-1),
// capped at 1h, with "equal jitter" (uniform in [d/2, d]). rnd returns [0,1).
func Backoff(attempt int, rnd func() float64) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := 5 * time.Second
	for i := 1; i < attempt && d < time.Hour; i++ {
		d *= 2
	}
	if d > time.Hour {
		d = time.Hour
	}
	return d/2 + time.Duration(rnd()*float64(d/2))
}

// Enqueue records an event and one pending delivery per active endpoint of the
// merchant. Call it inside the transaction that made the change.
func Enqueue(ctx context.Context, tx *sql.Tx, merchantID, eventType string, data any) (string, error) {
	payload, err := json.Marshal(data)
	if err != nil {
		return "", err
	}
	var eventID string
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO webhook_events (merchant_id, type, payload) VALUES ($1,$2,$3) RETURNING id`,
		merchantID, eventType, payload).Scan(&eventID); err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO webhook_deliveries (event_id, endpoint_id)
		SELECT $1, id FROM webhook_endpoints WHERE merchant_id=$2 AND active`, eventID, merchantID)
	return eventID, err
}

// Endpoint is a merchant's registered webhook URL.
type Endpoint struct {
	ID        string    `json:"id"`
	URL       string    `json:"url"`
	Secret    string    `json:"secret,omitempty"` // only returned at creation
	Active    bool      `json:"active"`
	CreatedAt time.Time `json:"created_at"`
}

// ValidateTarget rejects non-http(s) URLs and, unless allowPrivate, hosts that
// are literally private IPs. (The dispatcher also blocks private addresses at
// dial time, which defeats DNS-rebinding.)
func ValidateTarget(raw string, allowPrivate bool) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return errors.New("url must be an absolute http(s) URL")
	}
	if !allowPrivate {
		if ip := net.ParseIP(u.Hostname()); ip != nil && isPrivate(ip) {
			return errors.New("url points to a private address")
		}
		if strings.EqualFold(u.Hostname(), "localhost") {
			return errors.New("url points to localhost")
		}
	}
	return nil
}

func isPrivate(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast()
}

func CreateEndpoint(ctx context.Context, d *sql.DB, merchantID, rawURL string, allowPrivate bool) (*Endpoint, error) {
	if err := ValidateTarget(rawURL, allowPrivate); err != nil {
		return nil, err
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	ep := &Endpoint{URL: rawURL, Secret: "whsec_" + hex.EncodeToString(b), Active: true}
	err := d.QueryRowContext(ctx, `
		INSERT INTO webhook_endpoints (merchant_id, url, secret) VALUES ($1,$2,$3)
		RETURNING id, created_at`, merchantID, rawURL, ep.Secret).Scan(&ep.ID, &ep.CreatedAt)
	return ep, err
}

func ListEndpoints(ctx context.Context, d *sql.DB, merchantID string) ([]Endpoint, error) {
	rows, err := d.QueryContext(ctx, `
		SELECT id, url, active, created_at FROM webhook_endpoints
		 WHERE merchant_id=$1 ORDER BY created_at`, merchantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Endpoint{}
	for rows.Next() {
		var e Endpoint
		if err := rows.Scan(&e.ID, &e.URL, &e.Active, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

type Delivery struct {
	ID          string     `json:"id"`
	EventID     string     `json:"event_id"`
	EventType   string     `json:"event_type"`
	EndpointID  string     `json:"endpoint_id"`
	Status      string     `json:"status"`
	Attempts    int        `json:"attempts"`
	LastStatus  *int       `json:"last_http_status,omitempty"`
	LastError   *string    `json:"last_error,omitempty"`
	NextAttempt time.Time  `json:"next_attempt_at"`
	DeliveredAt *time.Time `json:"delivered_at,omitempty"`
}

func ListDeliveries(ctx context.Context, d *sql.DB, merchantID, status string, limit int) ([]Delivery, error) {
	rows, err := d.QueryContext(ctx, `
		SELECT dl.id, dl.event_id, e.type, dl.endpoint_id, dl.status, dl.attempts,
		       dl.last_status, dl.last_error, dl.next_attempt_at, dl.delivered_at
		  FROM webhook_deliveries dl JOIN webhook_events e ON e.id = dl.event_id
		 WHERE e.merchant_id=$1 AND ($2 = '' OR dl.status=$2)
		 ORDER BY dl.created_at DESC LIMIT $3`, merchantID, status, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Delivery{}
	for rows.Next() {
		var x Delivery
		var ls sql.NullInt64
		var le sql.NullString
		var da sql.NullTime
		if err := rows.Scan(&x.ID, &x.EventID, &x.EventType, &x.EndpointID, &x.Status, &x.Attempts,
			&ls, &le, &x.NextAttempt, &da); err != nil {
			return nil, err
		}
		if ls.Valid {
			v := int(ls.Int64)
			x.LastStatus = &v
		}
		if le.Valid {
			x.LastError = &le.String
		}
		if da.Valid {
			x.DeliveredAt = &da.Time
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// Retry re-queues a dead (or pending) delivery immediately.
func Retry(ctx context.Context, d *sql.DB, merchantID, deliveryID string) (bool, error) {
	res, err := d.ExecContext(ctx, `
		UPDATE webhook_deliveries dl SET status='pending', attempts=0, next_attempt_at=now()
		  FROM webhook_events e
		 WHERE dl.id=$1 AND e.id = dl.event_id AND e.merchant_id=$2 AND dl.status <> 'delivered'`,
		deliveryID, merchantID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}
