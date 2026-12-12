package metrics

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"sync"
	"time"
)

// DBCollector exposes queue depths and ages straight from Postgres at scrape time
// (cached for ttl so a busy scraper can't hammer the database). These are the numbers
// an on-call engineer actually alerts on: "payments stuck pending", "webhook backlog",
// "unprocessed callbacks", "open discrepancies".
func DBCollector(db *sql.DB, ttl time.Duration) func(io.Writer) {
	var mu sync.Mutex
	var cached []byte
	var at time.Time
	return func(w io.Writer) {
		mu.Lock()
		defer mu.Unlock()
		if time.Since(at) > ttl || cached == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			cached = collect(ctx, db)
			at = time.Now()
		}
		w.Write(cached)
	}
}

func collect(ctx context.Context, db *sql.DB) []byte {
	var b []byte
	emit := func(format string, a ...any) { b = append(b, fmt.Sprintf(format, a...)...) }

	group := func(name, help, q string) {
		rows, err := db.QueryContext(ctx, q)
		if err != nil {
			return
		}
		defer rows.Close()
		emit("# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
		for rows.Next() {
			var l string
			var n float64
			if rows.Scan(&l, &n) == nil {
				emit("%s{%s=%q} %g\n", name, labelName(name), l, n)
			}
		}
	}
	scalar := func(name, help, q string) {
		var v float64
		if db.QueryRowContext(ctx, q).Scan(&v) == nil {
			emit("# HELP %s %s\n# TYPE %s gauge\n%s %g\n", name, help, name, name, v)
		}
	}
	group("payflow_payments", "Payments by status.", `SELECT status, count(*) FROM payments GROUP BY status`)
	scalar("payflow_oldest_pending_payment_seconds", "Age of the oldest payment not yet sent to a provider.",
		`SELECT COALESCE(EXTRACT(epoch FROM now() - min(created_at)),0) FROM payments WHERE status='pending'`)
	scalar("payflow_oldest_processing_payment_seconds", "Age of the oldest payment awaiting a provider result.",
		`SELECT COALESCE(EXTRACT(epoch FROM now() - min(created_at)),0) FROM payments WHERE status='processing'`)
	group("payflow_webhook_deliveries", "Webhook deliveries by status.", `SELECT status, count(*) FROM webhook_deliveries GROUP BY status`)
	scalar("payflow_webhook_oldest_overdue_seconds", "How late the most overdue webhook delivery is.",
		`SELECT COALESCE(EXTRACT(epoch FROM now() - min(next_attempt_at)),0) FROM webhook_deliveries WHERE status='pending' AND next_attempt_at < now()`)
	scalar("payflow_callbacks_unprocessed", "Provider callbacks stored but not yet applied.",
		`SELECT count(*) FROM provider_callbacks WHERE processed_at IS NULL AND received_at > now() - interval '24 hours'`)
	group("payflow_discrepancies_open", "Unresolved reconciliation discrepancies by kind.",
		`SELECT kind, count(*) FROM discrepancies WHERE NOT resolved GROUP BY kind`)
	if rows, err := db.QueryContext(ctx, `SELECT rule, severity, count(*) FROM monitoring_alerts WHERE status='open' GROUP BY rule, severity`); err == nil {
		emit("# HELP payflow_alerts_open Open transaction-monitoring alerts.\n# TYPE payflow_alerts_open gauge\n")
		for rows.Next() {
			var rule, sev string
			var n float64
			if rows.Scan(&rule, &sev, &n) == nil {
				emit("payflow_alerts_open{rule=%q,severity=%q} %g\n", rule, sev, n)
			}
		}
		rows.Close()
	}
	scalar("payflow_invoices_open", "Subscription invoices issued but not yet collected.", `SELECT count(*) FROM invoices WHERE status='open'`)
	scalar("payflow_settlements_failed_24h", "Automatic settlements whose payout failed in the last 24 hours.",
		`SELECT count(*) FROM payments WHERE origin='settlement' AND status='failed' AND created_at > now() - interval '24 hours'`)
	return b
}

func labelName(metric string) string {
	switch metric {
	case "payflow_discrepancies_open":
		return "kind"
	default:
		return "status"
	}
}
