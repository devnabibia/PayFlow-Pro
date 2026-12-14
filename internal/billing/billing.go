// Package billing issues monthly subscription invoices from each merchant's plan and
// collects them from the merchant's balance. (Per-transaction fees are not invoiced: they
// are deducted at source when a payment settles; the invoice only reports them.)
//
// Invoices are unique per merchant and month, so running billing twice, or from two
// instances, is harmless. Collection is a ledger posting with a unique reference, and a
// merchant who cannot cover an invoice is never pushed negative: the invoice stays open
// and is retried.
package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/example/payflow/internal/ledger"
	"github.com/example/payflow/internal/metrics"
	"github.com/example/payflow/internal/reports"
	"github.com/example/payflow/internal/webhook"
)

type Invoice struct {
	ID              string     `json:"id"`
	MerchantID      string     `json:"merchant_id"`
	Period          string     `json:"period"`
	PlanID          string     `json:"plan_id"`
	Currency        string     `json:"currency"`
	SubscriptionFee int64      `json:"subscription_fee"`
	TransactionFees int64      `json:"transaction_fees"` // informational; already deducted from collections
	Status          string     `json:"status"`
	Attempts        int        `json:"attempts"`
	IssuedAt        time.Time  `json:"issued_at"`
	PaidAt          *time.Time `json:"paid_at,omitempty"`
}

const cols = `id, merchant_id, period, plan_id, currency, subscription_fee, transaction_fees, status, attempts, issued_at, paid_at`

type rowScanner interface{ Scan(dest ...any) error }

func scan(r rowScanner) (*Invoice, error) {
	var i Invoice
	var paid sql.NullTime
	if err := r.Scan(&i.ID, &i.MerchantID, &i.Period, &i.PlanID, &i.Currency, &i.SubscriptionFee, &i.TransactionFees,
		&i.Status, &i.Attempts, &i.IssuedAt, &paid); err != nil {
		return nil, err
	}
	if paid.Valid {
		i.PaidAt = &paid.Time
	}
	return &i, nil
}

// PreviousPeriod is the month before now, in East Africa Time ("2026-11" during December).
func PreviousPeriod(now time.Time) string {
	n := now.In(reports.Location)
	first := time.Date(n.Year(), n.Month(), 1, 0, 0, 0, 0, reports.Location)
	return first.AddDate(0, -1, 0).Format("2006-01")
}

func periodBounds(period string) (time.Time, time.Time, error) {
	start, err := time.ParseInLocation("2006-01", period, reports.Location)
	if err != nil {
		return start, start, fmt.Errorf("period must be YYYY-MM")
	}
	return start, start.AddDate(0, 1, 0), nil
}

// Result summarises a billing run.
type Result struct {
	Period    string `json:"period"`
	Issued    int    `json:"issued"`
	Paid      int    `json:"paid"`
	StillOpen int    `json:"still_open"`
}

// Run issues the period's invoices for every active merchant whose plan has a monthly fee,
// then tries to collect every open invoice for that period.
func Run(ctx context.Context, db *sql.DB, log *slog.Logger, period, currency string) (*Result, error) {
	from, to, err := periodBounds(period)
	if err != nil {
		return nil, err
	}
	res := &Result{Period: period}
	rows, err := db.QueryContext(ctx, `
		SELECT m.id, p.id, p.monthly_fee FROM merchants m JOIN fee_plans p ON p.id = m.plan_id
		 WHERE m.status = 'active' AND p.monthly_fee > 0 AND p.currency = $1
		   AND m.created_at < $2 ORDER BY m.id`, currency, to)
	if err != nil {
		return nil, err
	}
	type due struct {
		merchant, plan string
		fee            int64
	}
	var dues []due
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.merchant, &d.plan, &d.fee); err != nil {
			rows.Close()
			return nil, err
		}
		dues = append(dues, d)
	}
	rows.Close()
	for _, d := range dues {
		var txFees int64
		db.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(fee),0) FROM payments WHERE merchant_id=$1 AND kind='collection' AND status='succeeded'
			   AND settled_at >= $2 AND settled_at < $3`, d.merchant, from, to).Scan(&txFees)
		r, err := db.ExecContext(ctx, `
			INSERT INTO invoices (merchant_id, period, plan_id, currency, subscription_fee, transaction_fees)
			VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (merchant_id, period) DO NOTHING`,
			d.merchant, period, d.plan, currency, d.fee, txFees)
		if err != nil {
			return res, err
		}
		if n, _ := r.RowsAffected(); n == 1 {
			res.Issued++
			metrics.Default.Inc("payflow_invoices_issued_total")
		}

		// Keep an in-app reminder available to the merchant. The stable key makes
		// hourly billing runs idempotent and does not create duplicate inbox items.
		var invoiceID string
		var invoiceStatus string
		if err := db.QueryRowContext(ctx, `SELECT id::text, status FROM invoices WHERE merchant_id=$1 AND period=$2`, d.merchant, period).Scan(&invoiceID, &invoiceStatus); err != nil {
			return res, err
		}
		if invoiceStatus == "open" {
			body := fmt.Sprintf("Your %s subscription invoice is ready: %s %.2f. Keep sufficient wallet balance for automatic collection.", period, currency, float64(d.fee)/100)
			if _, err := db.ExecContext(ctx, `INSERT INTO merchant_notifications (merchant_id,type,title,body,dedupe_key)
				VALUES ($1,'billing','Subscription invoice ready',$2,$3) ON CONFLICT (merchant_id,dedupe_key) DO NOTHING`,
				d.merchant, body, "invoice-issued:"+invoiceID); err != nil {
				return res, err
			}
		}
	}
	// collect everything still open for this period
	open, err := db.QueryContext(ctx, `SELECT id FROM invoices WHERE period=$1 AND status='open' ORDER BY merchant_id`, period)
	if err != nil {
		return res, err
	}
	var ids []string
	for open.Next() {
		var id string
		if err := open.Scan(&id); err != nil {
			open.Close()
			return res, err
		}
		ids = append(ids, id)
	}
	open.Close()
	for _, id := range ids {
		paid, err := TryCollect(ctx, db, id)
		if err != nil {
			log.Error("invoice collection failed", "invoice", id, "err", err)
			res.StillOpen++
			continue
		}
		if paid {
			res.Paid++
		} else {
			res.StillOpen++
		}
	}
	return res, nil
}

// TryCollect debits the merchant's balance for an open invoice. It returns false (and
// records the attempt) when the balance cannot cover it.
func TryCollect(ctx context.Context, db *sql.DB, invoiceID string) (bool, error) {
	var paid bool
	insufficient := false
	err := func() error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		inv, err := scan(tx.QueryRowContext(ctx, `SELECT `+cols+` FROM invoices WHERE id::text=$1 FOR UPDATE`, invoiceID))
		if err != nil {
			return err
		}
		if inv.Status != "open" {
			return nil
		}
		wallet := "merchant:" + inv.MerchantID + ":wallet:" + inv.Currency
		for _, a := range []ledger.AccountSpec{
			{Code: wallet, Name: inv.MerchantID + " wallet", Type: "liability", NormalSide: "C", Currency: inv.Currency},
			{Code: "revenue:subscriptions:" + inv.Currency, Name: "subscription revenue", Type: "revenue", NormalSide: "C", Currency: inv.Currency},
		} {
			if err := ledger.EnsureAccount(ctx, tx, a); err != nil {
				return err
			}
		}
		_, err = ledger.Post(ctx, tx, ledger.Posting{
			Reference: "invoice:" + inv.ID, Description: "subscription " + inv.Period, Currency: inv.Currency,
			Entries: []ledger.Entry{
				{Account: wallet, Amount: inv.SubscriptionFee},
				{Account: "revenue:subscriptions:" + inv.Currency, Amount: -inv.SubscriptionFee},
			}})
		if errors.Is(err, ledger.ErrInsufficientFunds) {
			insufficient = true
			return nil // roll back the half-posted entries; record the attempt below
		}
		if errors.Is(err, ledger.ErrDuplicateReference) {
			return nil // already collected by a concurrent run
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE invoices SET status='paid', paid_at=now(), attempts=attempts+1, last_attempt_at=now() WHERE id=$1`, inv.ID); err != nil {
			return err
		}
		inv.Status = "paid"
		if _, err := webhook.Enqueue(ctx, tx, inv.MerchantID, "invoice.paid", inv); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO merchant_notifications (merchant_id,type,title,body,dedupe_key)
			VALUES ($1,'billing','Subscription payment received',$2,$3)
			ON CONFLICT (merchant_id,dedupe_key) DO NOTHING`,
			inv.MerchantID, fmt.Sprintf("Your %s subscription invoice has been paid successfully.", inv.Period), "invoice-paid:"+inv.ID); err != nil {
			return err
		}
		paid = true
		return tx.Commit()
	}()
	if err != nil {
		return false, err
	}
	if insufficient {
		_, err = db.ExecContext(ctx, `UPDATE invoices SET attempts=attempts+1, last_attempt_at=now() WHERE id::text=$1 AND status='open'`, invoiceID)
		if err != nil {
			return false, err
		}
		var merchantID, period, currency string
		var fee int64
		if err = db.QueryRowContext(ctx, `SELECT merchant_id,period,currency,subscription_fee FROM invoices WHERE id::text=$1 AND status='open'`, invoiceID).Scan(&merchantID, &period, &currency, &fee); err != nil {
			return false, err
		}
		// RetryOpen runs daily; one reminder per invoice per EAT calendar day avoids
		// spamming merchants while still reminding them after each failed retry.
		reminderKey := "invoice-failed:" + invoiceID + ":" + time.Now().In(reports.Location).Format("2006-01-02")
		body := fmt.Sprintf("We couldn't collect your %s subscription invoice (%s %.2f). Please top up your PayFlow wallet; we'll retry automatically.", period, currency, float64(fee)/100)
		_, err = db.ExecContext(ctx, `INSERT INTO merchant_notifications (merchant_id,type,title,body,dedupe_key)
			VALUES ($1,'billing','Subscription payment needs attention',$2,$3)
			ON CONFLICT (merchant_id,dedupe_key) DO NOTHING`, merchantID, body, reminderKey)
		metrics.Default.Inc("payflow_invoices_unpaid_total")
		return false, err
	}
	if paid {
		metrics.Default.Inc("payflow_invoices_paid_total")
	}
	return paid, nil
}

// RetryOpen retries every open invoice that has not been attempted in the last day.
func RetryOpen(ctx context.Context, db *sql.DB, log *slog.Logger) (int, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id FROM invoices WHERE status='open' AND attempts < 30
		   AND (last_attempt_at IS NULL OR last_attempt_at < now() - interval '1 day') ORDER BY issued_at LIMIT 200`)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	n := 0
	for _, id := range ids {
		paid, err := TryCollect(ctx, db, id)
		if err != nil {
			log.Error("invoice retry failed", "invoice", id, "err", err)
			continue
		}
		if paid {
			n++
		}
	}
	return n, nil
}

func List(ctx context.Context, db *sql.DB, merchantID string, limit int) ([]*Invoice, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+cols+` FROM invoices WHERE merchant_id=$1 ORDER BY period DESC LIMIT $2`, merchantID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Invoice{}
	for rows.Next() {
		i, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

func Get(ctx context.Context, db *sql.DB, merchantID, id string) (*Invoice, error) {
	i, err := scan(db.QueryRowContext(ctx, `SELECT `+cols+` FROM invoices WHERE id::text=$1 AND merchant_id=$2`, id, merchantID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return i, err
}

// Void cancels an open invoice (for example a billing error). Paid invoices cannot be voided here.
func Void(ctx context.Context, db *sql.DB, id string) (bool, error) {
	res, err := db.ExecContext(ctx, `UPDATE invoices SET status='void' WHERE id::text=$1 AND status='open'`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}
