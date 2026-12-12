// Package jobs holds the scheduled background work that keeps a payment system honest
// without anyone asking: continuous ledger auditing, scheduled reconciliation and
// data retention.
package jobs

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/example/payflow/internal/billing"
	"github.com/example/payflow/internal/ledger"
	"github.com/example/payflow/internal/metrics"
	"github.com/example/payflow/internal/monitoring"
	"github.com/example/payflow/internal/payments"
	"github.com/example/payflow/internal/provider"
	"github.com/example/payflow/internal/recon"
	"github.com/example/payflow/internal/reports"
)

type Config struct {
	DB        *sql.DB
	Recon     *recon.Service
	Payments  *payments.Service // settlements
	Currency  string
	Providers map[string]provider.Provider
	Log       *slog.Logger

	InvariantsEvery time.Duration // 0 disables
	ReconEvery      time.Duration // 0 disables
	ReconWindow     time.Duration // how far back each scheduled run looks (default 48h)
	ReconGrace      time.Duration // newest payments not yet expected on the statement (default 30m)
	RetentionEvery  time.Duration // 0 disables
	SettlementEvery time.Duration // 0 disables: sweep balances of merchants on a daily schedule
	BillingEvery    time.Duration // 0 disables: issue and collect last month's subscription invoices
	MonitoringEvery time.Duration // 0 disables: failure-ratio and refund-ratio sweeps
	Retention       RetentionPolicy
}

// RetentionPolicy bounds the tables that would otherwise grow forever.
// Dead webhook deliveries and unresolved discrepancies are never deleted here:
// they are waiting for a human.
type RetentionPolicy struct {
	DeliveredWebhooks time.Duration // delivered deliveries and their events
	DeadWebhooks      time.Duration // dead deliveries are kept much longer
	Callbacks         time.Duration // processed provider callbacks
}

func DefaultRetention() RetentionPolicy {
	return RetentionPolicy{DeliveredWebhooks: 30 * 24 * time.Hour, DeadWebhooks: 180 * 24 * time.Hour, Callbacks: 90 * 24 * time.Hour}
}

func (c Config) withDefaults() Config {
	if c.ReconWindow == 0 {
		c.ReconWindow = 48 * time.Hour
	}
	if c.ReconGrace == 0 {
		c.ReconGrace = 30 * time.Minute
	}
	return c
}

func (c Config) cur() string {
	if c.Currency == "" {
		return "KES"
	}
	return c.Currency
}

// Run starts the enabled loops and blocks until ctx is cancelled.
func Run(ctx context.Context, c Config) {
	c = c.withDefaults()
	metrics.Default.Help("payflow_ledger_invariants_ok", "1 if the last full ledger audit found no violations, else 0.")
	every := func(d time.Duration, fn func()) {
		if d <= 0 {
			return
		}
		go func() {
			t := time.NewTicker(d)
			defer t.Stop()
			fn() // run once at start so gauges aren't empty until the first tick
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					fn()
				}
			}
		}()
	}
	every(c.InvariantsEvery, func() { CheckInvariants(ctx, c.DB, c.Log) })
	every(c.SettlementEvery, func() {
		if c.Payments == nil {
			return
		}
		if n, err := c.Payments.RunAllSettlements(ctx, time.Now().In(reports.Location)); err != nil {
			c.Log.Error("settlement run failed", "err", err)
		} else if n > 0 {
			c.Log.Info("scheduled settlements created", "count", n)
		}
	})
	every(c.BillingEvery, func() {
		// Idempotent: issuing is unique per merchant+month and collection is a unique ledger posting,
		// so running this hourly just retries merchants who could not pay earlier.
		res, err := billing.Run(ctx, c.DB, c.Log, billing.PreviousPeriod(time.Now()), c.cur())
		if err != nil {
			c.Log.Error("billing run failed", "err", err)
		} else if res.Issued > 0 || res.Paid > 0 {
			c.Log.Info("billing run", "period", res.Period, "issued", res.Issued, "paid", res.Paid, "open", res.StillOpen)
		}
		if _, err := billing.RetryOpen(ctx, c.DB, c.Log); err != nil {
			c.Log.Error("invoice retry failed", "err", err)
		}
	})
	every(c.MonitoringEvery, func() {
		if n, err := monitoring.Sweep(ctx, c.DB); err != nil {
			c.Log.Error("monitoring sweep failed", "err", err)
		} else if n > 0 {
			c.Log.Warn("monitoring alerts raised", "count", n)
		}
	})
	every(c.ReconEvery, func() { ReconcileAll(ctx, c) })
	every(c.RetentionEvery, func() {
		n, err := ApplyRetention(ctx, c.DB, c.Retention)
		if err != nil {
			c.Log.Error("retention failed", "err", err)
		} else if n.total() > 0 {
			c.Log.Info("retention pruned old rows", "deliveries", n.Deliveries, "events", n.Events, "callbacks", n.Callbacks)
		}
	})
	<-ctx.Done()
}

// CheckInvariants audits the whole ledger, publishes the result as a metric and logs
// loudly on failure. It returns the violations found.
func CheckInvariants(ctx context.Context, db *sql.DB, log *slog.Logger) []string {
	v, err := ledger.VerifyInvariants(ctx, db)
	if err != nil {
		if ctx.Err() == nil {
			log.Error("ledger audit could not run", "err", err)
		}
		return nil
	}
	if len(v) == 0 {
		metrics.Default.SetGauge("payflow_ledger_invariants_ok", 1)
		return nil
	}
	metrics.Default.SetGauge("payflow_ledger_invariants_ok", 0)
	log.Error("LEDGER INVARIANT VIOLATION", "violations", v)
	return v
}

// ReconcileAll reconciles every provider that has data to reconcile against. Providers
// that can't export a statement via API are skipped unless a statement was uploaded
// for the window: reconciling against nothing would flag every settled payment.
func ReconcileAll(ctx context.Context, c Config) {
	c = c.withDefaults()
	to := time.Now()
	from := to.Add(-c.ReconWindow)
	for name, p := range c.Providers {
		if _, ok := p.(provider.StatementFetcher); !ok {
			var n int
			if err := c.DB.QueryRowContext(ctx, `SELECT count(*) FROM statement_lines WHERE provider=$1 AND occurred_at >= $2`, name, from).Scan(&n); err != nil {
				c.Log.Error("scheduled reconciliation: statement lookup failed", "provider", name, "err", err)
				continue
			}
			if n == 0 {
				c.Log.Info("scheduled reconciliation skipped: no statement uploaded for window", "provider", name)
				continue
			}
		}
		rep, err := c.Recon.Run(ctx, name, from, to, c.ReconGrace)
		if err != nil {
			c.Log.Error("scheduled reconciliation failed", "provider", name, "err", err)
			continue
		}
		metrics.Default.Inc("payflow_reconciliation_runs_total", "provider", name)
		lvl := slog.LevelInfo
		if rep.NewDiscrepancies > 0 || !rep.LedgerOK {
			lvl = slog.LevelWarn
		}
		c.Log.Log(ctx, lvl, "scheduled reconciliation finished", "provider", name,
			"payments", rep.PaymentsChecked, "lines", rep.LinesChecked, "new_discrepancies", rep.NewDiscrepancies, "ledger_ok", rep.LedgerOK)
	}
}

type Pruned struct{ Deliveries, Events, Callbacks int64 }

func (p Pruned) total() int64 { return p.Deliveries + p.Events + p.Callbacks }

// ApplyRetention deletes expired rows. Order matters for the foreign keys:
// deliveries first, then events that no longer have any delivery.
func ApplyRetention(ctx context.Context, db *sql.DB, pol RetentionPolicy) (Pruned, error) {
	var out Pruned
	res, err := db.ExecContext(ctx, `
		DELETE FROM webhook_deliveries
		 WHERE (status='delivered' AND delivered_at < now() - make_interval(secs => $1))
		    OR (status='dead' AND created_at < now() - make_interval(secs => $2))`,
		pol.DeliveredWebhooks.Seconds(), pol.DeadWebhooks.Seconds())
	if err != nil {
		return out, err
	}
	out.Deliveries, _ = res.RowsAffected()
	res, err = db.ExecContext(ctx, `
		DELETE FROM webhook_events e
		 WHERE e.created_at < now() - make_interval(secs => $1)
		   AND NOT EXISTS (SELECT 1 FROM webhook_deliveries d WHERE d.event_id = e.id)`,
		pol.DeliveredWebhooks.Seconds())
	if err != nil {
		return out, err
	}
	out.Events, _ = res.RowsAffected()
	res, err = db.ExecContext(ctx, `
		DELETE FROM provider_callbacks
		 WHERE processed_at IS NOT NULL AND received_at < now() - make_interval(secs => $1)`, pol.Callbacks.Seconds())
	if err != nil {
		return out, err
	}
	out.Callbacks, _ = res.RowsAffected()
	return out, nil
}
