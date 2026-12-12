// Package monitoring watches transactions for risky patterns. Rules run inline when a
// payment is created (cheap indexed queries; they can flag or block) and as periodic
// sweeps over aggregates (failure and refund ratios).
//
// It is operational tooling, not a compliance programme: thresholds are configurable
// defaults that a compliance officer must set for the business. Alerts about customer
// behaviour (amount, structuring, new destinations, velocity) are INTERNAL and are not
// shown to the merchant; telling a party they have been flagged can be inappropriate
// in AML practice, so check your own obligations. Operational alerts (failure and
// refund ratios, request bursts) are visible to the merchant.
package monitoring

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

const (
	ActionFlag  = "flag"
	ActionBlock = "block"

	RuleAmountOver    = "amount_over"
	RuleVelocityDest  = "velocity_destination"
	RuleBurst         = "request_burst"
	RuleStructuring   = "structuring"
	RuleNewDestPayout = "new_destination_payout"
	RuleFailureRatio  = "failure_ratio"
	RuleRefundRatio   = "refund_ratio"
)

// Config holds the thresholds. A zero value disables that rule. Merchants can override
// any subset through merchants.monitoring_config (JSON); everything else keeps the default.
type Config struct {
	AmountOver          int64   `json:"amount_over"` // minor units
	AmountOverAction    string  `json:"amount_over_action"`
	VelocityDest        int     `json:"velocity_dest"`
	VelocityDestMinutes int     `json:"velocity_dest_minutes"`
	VelocityDestAction  string  `json:"velocity_dest_action"`
	BurstPerMinute      int     `json:"burst_per_minute"`
	StructuringCount    int     `json:"structuring_count"` // payments within 90-100% of amount_over to one destination in 24h
	NewDestPayout       int64   `json:"new_destination_payout"`
	NewDestAction       string  `json:"new_destination_action"`
	FailureRatio        float64 `json:"failure_ratio"`
	FailureMinCount     int     `json:"failure_min_count"`
	RefundRatio         float64 `json:"refund_ratio"`
}

// Defaults are deliberately flag-only: blocking is opt-in per merchant.
func Defaults() Config {
	return Config{
		AmountOver: 100_000_000, AmountOverAction: ActionFlag, // KES 1,000,000
		VelocityDest: 5, VelocityDestMinutes: 10, VelocityDestAction: ActionFlag,
		BurstPerMinute:   120,
		StructuringCount: 3,
		NewDestPayout:    10_000_000, NewDestAction: ActionFlag, // KES 100,000
		FailureRatio: 0.5, FailureMinCount: 20,
		RefundRatio: 0.3,
	}
}

// Merge overlays a merchant's JSON overrides on the defaults.
func Merge(def Config, overrides []byte) (Config, error) {
	if len(overrides) == 0 || string(overrides) == "{}" || string(overrides) == "null" {
		return def, nil
	}
	if err := json.Unmarshal(overrides, &def); err != nil {
		return Defaults(), fmt.Errorf("invalid monitoring_config: %w", err)
	}
	for _, a := range []string{def.AmountOverAction, def.VelocityDestAction, def.NewDestAction} {
		if a != ActionFlag && a != ActionBlock {
			return Defaults(), fmt.Errorf("invalid monitoring_config: action must be %q or %q", ActionFlag, ActionBlock)
		}
	}
	return def, nil
}

type Facts struct {
	MerchantID  string
	Kind        string // collection | payout
	Provider    string
	Destination string
	Amount      int64
}

type Alert struct {
	Rule       string `json:"rule"`
	Severity   string `json:"severity"`
	Visibility string `json:"visibility"`
	Action     string `json:"action"` // flagged | blocked
	Subject    string `json:"subject"`
	Detail     string `json:"detail"`
	DedupeKey  string `json:"-"`
}

type Decision struct {
	Alerts      []Alert
	Blocked     bool
	BlockReason string
}

type querier interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
}

type execer interface {
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
}

func (d *Decision) add(a Alert, action string) {
	if action == ActionBlock {
		a.Action = "blocked"
		d.Blocked = true
		if d.BlockReason == "" {
			d.BlockReason = a.Detail
		}
	} else {
		a.Action = "flagged"
	}
	d.Alerts = append(d.Alerts, a)
}

// Evaluate runs the inline rules for a payment about to be created. q should be the
// creating transaction. Counts exclude the payment being evaluated, so thresholds are
// compared with count+1. Concurrent requests can each pass just under a threshold;
// this is monitoring, not a hard rate limit.
func Evaluate(ctx context.Context, q querier, cfg Config, f Facts) (Decision, error) {
	var d Decision
	bucket := time.Now().UTC().Format("200601021504")[:11] // ~10 minute bucket

	if cfg.AmountOver > 0 && f.Amount >= cfg.AmountOver {
		d.add(Alert{Rule: RuleAmountOver, Severity: "medium", Visibility: "internal", Subject: f.Destination,
			Detail: fmt.Sprintf("%s of %d (minor units) is at or above the review threshold %d", f.Kind, f.Amount, cfg.AmountOver)},
			cfg.AmountOverAction)
	}

	if cfg.VelocityDest > 0 && cfg.VelocityDestMinutes > 0 {
		var n int
		if err := q.QueryRowContext(ctx, `
			SELECT count(*) FROM payments WHERE merchant_id=$1 AND destination=$2 AND kind=$3
			   AND created_at > now() - make_interval(mins => $4)`,
			f.MerchantID, f.Destination, f.Kind, cfg.VelocityDestMinutes).Scan(&n); err != nil {
			return d, err
		}
		if n+1 >= cfg.VelocityDest {
			d.add(Alert{Rule: RuleVelocityDest, Severity: "medium", Visibility: "internal", Subject: f.Destination,
				DedupeKey: f.Destination + ":" + bucket,
				Detail:    fmt.Sprintf("%d %s payments to the same destination within %d minutes", n+1, f.Kind, cfg.VelocityDestMinutes)},
				cfg.VelocityDestAction)
		}
	}

	if cfg.BurstPerMinute > 0 {
		var n int
		if err := q.QueryRowContext(ctx, `
			SELECT count(*) FROM payments WHERE merchant_id=$1 AND created_at > now() - interval '1 minute'`,
			f.MerchantID).Scan(&n); err != nil {
			return d, err
		}
		if n+1 >= cfg.BurstPerMinute {
			d.add(Alert{Rule: RuleBurst, Severity: "low", Visibility: "merchant", Subject: f.MerchantID,
				DedupeKey: bucket, Detail: fmt.Sprintf("%d payments created in the last minute", n+1)}, ActionFlag)
		}
	}

	if f.Kind == "collection" && cfg.AmountOver > 0 && cfg.StructuringCount > 0 {
		lo, hi := cfg.AmountOver*9/10, cfg.AmountOver
		if f.Amount >= lo && f.Amount < hi {
			var n int
			if err := q.QueryRowContext(ctx, `
				SELECT count(*) FROM payments WHERE merchant_id=$1 AND destination=$2 AND kind='collection'
				   AND amount >= $3 AND amount < $4 AND created_at > now() - interval '24 hours'`,
				f.MerchantID, f.Destination, lo, hi).Scan(&n); err != nil {
				return d, err
			}
			if n+1 >= cfg.StructuringCount {
				d.add(Alert{Rule: RuleStructuring, Severity: "high", Visibility: "internal", Subject: f.Destination,
					DedupeKey: f.Destination + ":" + time.Now().UTC().Format("20060102"),
					Detail:    fmt.Sprintf("%d payments just below the %d review threshold to one destination in 24h", n+1, cfg.AmountOver)},
					ActionFlag)
			}
		}
	}

	if f.Kind == "payout" && cfg.NewDestPayout > 0 && f.Amount >= cfg.NewDestPayout {
		var seen bool
		if err := q.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM payments WHERE merchant_id=$1 AND destination=$2
			                  AND kind IN ('payout','refund') AND status='succeeded')`,
			f.MerchantID, f.Destination).Scan(&seen); err != nil {
			return d, err
		}
		if !seen {
			d.add(Alert{Rule: RuleNewDestPayout, Severity: "high", Visibility: "internal", Subject: f.Destination,
				Detail: fmt.Sprintf("payout of %d to a destination this merchant has never successfully paid", f.Amount)},
				cfg.NewDestAction)
		}
	}
	return d, nil
}

// Record stores a decision's alerts. paymentID may be empty (blocked requests create no
// payment). Duplicate dedupe keys are ignored, so a burst cannot flood the table.
func Record(ctx context.Context, e execer, merchantID, paymentID string, alerts []Alert) error {
	for _, a := range alerts {
		var pid any
		if paymentID != "" {
			pid = paymentID
		}
		var dk any
		if a.DedupeKey != "" {
			dk = a.DedupeKey
		}
		if _, err := e.ExecContext(ctx, `
			INSERT INTO monitoring_alerts (merchant_id, rule, severity, visibility, action, payment_id, subject, detail, dedupe_key)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
			ON CONFLICT (merchant_id, rule, dedupe_key) WHERE dedupe_key IS NOT NULL DO NOTHING`,
			merchantID, a.Rule, a.Severity, a.Visibility, a.Action, pid, a.Subject, a.Detail, dk); err != nil {
			return err
		}
	}
	return nil
}

// Sweep evaluates the aggregate rules for every merchant and records new alerts.
// It is idempotent per hour/day thanks to dedupe keys. It returns how many were new.
func Sweep(ctx context.Context, db *sql.DB) (int, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, monitoring_config FROM merchants WHERE status = 'active'`)
	if err != nil {
		return 0, err
	}
	type m struct {
		id  string
		raw []byte
	}
	var ms []m
	for rows.Next() {
		var x m
		if err := rows.Scan(&x.id, &x.raw); err != nil {
			rows.Close()
			return 0, err
		}
		ms = append(ms, x)
	}
	rows.Close()
	created := 0
	now := time.Now().UTC()
	for _, x := range ms {
		cfg, err := Merge(Defaults(), x.raw)
		if err != nil {
			cfg = Defaults()
		}
		var alerts []Alert
		if cfg.FailureRatio > 0 {
			var total, failed int
			if err := db.QueryRowContext(ctx, `
				SELECT count(*), count(*) FILTER (WHERE status='failed') FROM payments
				 WHERE merchant_id=$1 AND kind='collection' AND status IN ('succeeded','failed')
				   AND updated_at > now() - interval '1 hour'`, x.id).Scan(&total, &failed); err != nil {
				return created, err
			}
			if total >= cfg.FailureMinCount && float64(failed)/float64(total) >= cfg.FailureRatio {
				alerts = append(alerts, Alert{Rule: RuleFailureRatio, Severity: "medium", Visibility: "merchant", Action: "flagged",
					Subject: x.id, DedupeKey: now.Format("2006010215"),
					Detail: fmt.Sprintf("%d of %d collections failed in the last hour", failed, total)})
			}
		}
		if cfg.RefundRatio > 0 {
			var coll, refunds int64
			if err := db.QueryRowContext(ctx, `
				SELECT COALESCE(SUM(amount) FILTER (WHERE kind='collection' AND status='succeeded'),0),
				       COALESCE(SUM(amount) FILTER (WHERE kind='refund' AND status IN ('processing','succeeded')),0)
				  FROM payments WHERE merchant_id=$1 AND created_at > now() - interval '24 hours'`, x.id).Scan(&coll, &refunds); err != nil {
				return created, err
			}
			if coll >= 1_000_000 && float64(refunds)/float64(coll) >= cfg.RefundRatio { // at least KES 10,000 of volume
				alerts = append(alerts, Alert{Rule: RuleRefundRatio, Severity: "medium", Visibility: "merchant", Action: "flagged",
					Subject: x.id, DedupeKey: now.Format("20060102"),
					Detail: fmt.Sprintf("refunds are %.0f%% of collections over the last 24 hours", 100*float64(refunds)/float64(coll))})
			}
		}
		for _, a := range alerts {
			res, err := db.ExecContext(ctx, `
				INSERT INTO monitoring_alerts (merchant_id, rule, severity, visibility, action, subject, detail, dedupe_key)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
				ON CONFLICT (merchant_id, rule, dedupe_key) WHERE dedupe_key IS NOT NULL DO NOTHING`,
				x.id, a.Rule, a.Severity, a.Visibility, a.Action, a.Subject, a.Detail, a.DedupeKey)
			if err != nil {
				return created, err
			}
			if n, _ := res.RowsAffected(); n == 1 {
				created++
			}
		}
	}
	return created, nil
}
