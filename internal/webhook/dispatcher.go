package webhook

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/example/payflow/internal/metrics"
)

type Dispatcher struct {
	DB          *sql.DB
	Log         *slog.Logger
	HTTP        *http.Client
	MaxAttempts int
	Lease       time.Duration // how long a claimed delivery is invisible to other workers
	BatchSize   int
	Poll        time.Duration
	BackoffFn   func(attempt int) time.Duration // overridable in tests
}

func NewDispatcher(d *sql.DB, log *slog.Logger, maxAttempts int, allowPrivate bool) *Dispatcher {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	if !allowPrivate {
		// Checked on the resolved IP at connect time, so DNS rebinding can't smuggle
		// a request to an internal address past ValidateTarget.
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if ip := net.ParseIP(host); ip != nil && isPrivate(ip) {
				return fmt.Errorf("blocked: %s is a private address", host)
			}
			return nil
		}
	}
	return &Dispatcher{
		DB: d, Log: log, MaxAttempts: maxAttempts,
		Lease: 60 * time.Second, BatchSize: 16, Poll: 500 * time.Millisecond,
		BackoffFn: func(a int) time.Duration { return Backoff(a, rand.Float64) },
		HTTP: &http.Client{
			Timeout:       10 * time.Second,
			Transport:     &http.Transport{DialContext: dialer.DialContext, MaxIdleConnsPerHost: 8},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Run delivers until ctx is cancelled.
func (d *Dispatcher) Run(ctx context.Context) {
	for ctx.Err() == nil {
		n, err := d.DeliverBatch(ctx)
		if err != nil && ctx.Err() == nil {
			d.Log.Error("webhook batch failed", "err", err)
		}
		if n == 0 || err != nil {
			select {
			case <-ctx.Done():
			case <-time.After(d.Poll):
			}
		}
	}
}

type job struct {
	id        string
	attempts  int
	eventID   string
	eventType string
	payload   []byte
	createdAt time.Time
	url       string
	secret    string
}

// DeliverBatch claims up to BatchSize due deliveries, sends them concurrently and
// records the outcome. It returns the number claimed.
func (d *Dispatcher) DeliverBatch(ctx context.Context) (int, error) {
	rows, err := d.DB.QueryContext(ctx, `
		WITH due AS (
			SELECT id FROM webhook_deliveries
			 WHERE status='pending' AND next_attempt_at <= now()
			 ORDER BY next_attempt_at LIMIT $1 FOR UPDATE SKIP LOCKED
		), claimed AS (
			UPDATE webhook_deliveries w
			   SET attempts = w.attempts + 1, next_attempt_at = now() + make_interval(secs => $2)
			  FROM due WHERE w.id = due.id
			RETURNING w.id, w.event_id, w.endpoint_id, w.attempts
		)
		SELECT c.id, c.attempts, e.id, e.type, e.payload, e.created_at, ep.url, ep.secret
		  FROM claimed c
		  JOIN webhook_events e ON e.id = c.event_id
		  JOIN webhook_endpoints ep ON ep.id = c.endpoint_id`,
		d.BatchSize, d.Lease.Seconds())
	if err != nil {
		return 0, err
	}
	var jobs []job
	for rows.Next() {
		var j job
		if err := rows.Scan(&j.id, &j.attempts, &j.eventID, &j.eventType, &j.payload, &j.createdAt, &j.url, &j.secret); err != nil {
			rows.Close()
			return 0, err
		}
		jobs = append(jobs, j)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			d.deliver(ctx, j)
		}(j)
	}
	wg.Wait()
	return len(jobs), nil
}

func (d *Dispatcher) deliver(ctx context.Context, j job) {
	body, _ := json.Marshal(struct {
		ID        string          `json:"id"`
		Type      string          `json:"type"`
		CreatedAt time.Time       `json:"created_at"`
		Data      json.RawMessage `json:"data"`
	}{j.eventID, j.eventType, j.createdAt.UTC(), j.payload})

	status, err := d.post(ctx, j, body)
	if err == nil && status >= 200 && status < 300 {
		metrics.Default.Inc("payflow_webhook_attempts_total", "result", "delivered")
		if _, e := d.DB.ExecContext(context.WithoutCancel(ctx), `
			UPDATE webhook_deliveries SET status='delivered', delivered_at=now(),
			       last_status=$2, last_error=NULL WHERE id=$1`, j.id, status); e != nil {
			d.Log.Error("recording delivery failed", "delivery", j.id, "err", e)
		}
		return
	}

	msg := fmt.Sprintf("http %d", status)
	if err != nil {
		msg = err.Error()
	}
	var execErr error
	if j.attempts >= d.MaxAttempts {
		metrics.Default.Inc("payflow_webhook_attempts_total", "result", "dead")
		_, execErr = d.DB.ExecContext(context.WithoutCancel(ctx), `
			UPDATE webhook_deliveries SET status='dead', last_status=NULLIF($2,0), last_error=$3 WHERE id=$1`,
			j.id, status, msg)
		d.Log.Warn("webhook delivery dead-lettered", "delivery", j.id, "attempts", j.attempts, "error", msg)
	} else {
		metrics.Default.Inc("payflow_webhook_attempts_total", "result", "retry")
		delay := d.BackoffFn(j.attempts)
		_, execErr = d.DB.ExecContext(context.WithoutCancel(ctx), `
			UPDATE webhook_deliveries SET next_attempt_at = now() + make_interval(secs => $2),
			       last_status=NULLIF($3,0), last_error=$4 WHERE id=$1`,
			j.id, delay.Seconds(), status, msg)
	}
	if execErr != nil {
		d.Log.Error("recording delivery failure failed", "delivery", j.id, "err", execErr)
	}
}

func (d *Dispatcher) post(ctx context.Context, j job, body []byte) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, j.url, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	ts := time.Now().Unix()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "PayFlow-Webhooks/1.0")
	req.Header.Set("X-PayFlow-Event-Id", j.eventID)
	req.Header.Set("X-PayFlow-Event-Type", j.eventType)
	req.Header.Set("X-PayFlow-Delivery-Attempt", strconv.Itoa(j.attempts))
	req.Header.Set("X-PayFlow-Signature", SignatureHeader(j.secret, ts, body))
	resp, err := d.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return resp.StatusCode, nil
}
