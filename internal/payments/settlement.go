package payments

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/example/payflow/internal/db"
	"github.com/example/payflow/internal/ledger"
	"github.com/example/payflow/internal/metrics"
	"github.com/example/payflow/internal/pricing"
)

// WalletCode is the ledger account that holds what the platform owes a merchant.
func WalletCode(merchantID, currency string) string { return walletCode(merchantID, currency) }

// Settlement is one automatic payout of a merchant's balance to their own account.
type Settlement struct {
	ID         string    `json:"id"`
	Currency   string    `json:"currency"`
	PeriodDate string    `json:"period_date"`
	Amount     int64     `json:"amount"`
	PaymentID  *string   `json:"payment_id"`
	Status     string    `json:"status"` // status of the underlying payout
	CreatedAt  time.Time `json:"created_at"`
}

// RunSettlement sweeps the merchant's available balance to their configured settlement
// account, at most once per day (Africa/Nairobi), for merchants with a daily schedule or
// when an operator runs it explicitly. It returns (nil, nil) when there is nothing to do:
// no schedule or destination, an inactive merchant, a balance below the minimum, a
// settlement already made today, or too many failures today.
//
// Safety properties: the merchant row is locked (FOR UPDATE) so two runs cannot both
// settle; the (merchant, currency, day) unique key makes a second attempt a no-op; and the
// payout is an ordinary payout, so the funds are held before anything is sent.
func (s *Service) RunSettlement(ctx context.Context, merchantID string, day time.Time) (*Payment, error) {
	currency := s.Cfg.Currency
	date := day.Format("2006-01-02")
	var out *Payment
	err := db.InTx(ctx, s.DB, func(tx *sql.Tx) error {
		out = nil
		var status, planID string
		var prov, dest sql.NullString
		var minAmt int64
		err := tx.QueryRowContext(ctx, `
			SELECT status, plan_id, settlement_provider, settlement_destination, settlement_min_amount
			  FROM merchants WHERE id=$1 FOR UPDATE`, merchantID).Scan(&status, &planID, &prov, &dest, &minAmt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if status != "active" || !prov.Valid || !dest.Valid || prov.String == "" || dest.String == "" {
			return nil
		}

		// a failed settlement frees the day for a retry, but only a few times
		var failedToday int
		if err := tx.QueryRowContext(ctx, `
			SELECT count(*) FROM payments WHERE merchant_id=$1 AND origin='settlement' AND status='failed'
			   AND reference = $2`, merchantID, "settlement-"+date).Scan(&failedToday); err != nil {
			return err
		}
		if failedToday >= 3 {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM settlements s USING payments p
			 WHERE s.payment_id = p.id AND p.status='failed' AND s.merchant_id=$1 AND s.currency=$2 AND s.period_date=$3::date`,
			merchantID, currency, date); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM settlements WHERE merchant_id=$1 AND currency=$2 AND period_date=$3::date)`,
			merchantID, currency, date).Scan(&exists); err != nil || exists {
			return err
		}

		bal, err := ledger.Balance(ctx, tx, walletCode(merchantID, currency))
		if errors.Is(err, ledger.ErrUnknownAccount) {
			return nil // never had any activity
		}
		if err != nil {
			return err
		}
		plan, err := pricing.ByID(ctx, tx, planID)
		if err != nil {
			return err
		}
		// Solve amount + fee(amount) <= balance, in whole currency units.
		amount := bal
		var fee int64
		for i := 0; i < 4; i++ {
			fee = plan.Quote(prov.String, string(KindPayout), amount)
			if amount+fee <= bal {
				break
			}
			amount = bal - fee
		}
		amount -= amount % 100
		fee = plan.Quote(prov.String, string(KindPayout), amount)
		if amount <= 0 || amount+fee > bal || amount < maxInt64(minAmt, 100) {
			return nil
		}
		prv, ok := s.Providers[prov.String]
		if !ok {
			return ErrUnknownProvider
		}
		if err := prv.Validate("payout", amount, dest.String); err != nil {
			return fmt.Errorf("settlement for %s cannot be paid out: %w", merchantID, err)
		}
		p, err := s.insertPaymentTx(ctx, tx, newPayment{
			MerchantID: merchantID, Kind: string(KindPayout), Provider: prov.String, Currency: currency,
			Destination: dest.String, Reference: "settlement-" + date, Description: "settlement " + date,
			Origin: OriginSettlement, Amount: amount, Fee: fee, PlanID: plan.ID})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO settlements (merchant_id, currency, period_date, amount, payment_id) VALUES ($1,$2,$3::date,$4,$5)`,
			merchantID, currency, date, amount, p.ID); err != nil {
			return err
		}
		out = p
		return nil
	})
	if err == nil && out != nil {
		metrics.Default.Inc("payflow_settlements_total")
		s.Log.Info("settlement created", "merchant", merchantID, "payment", out.ID, "amount", out.Amount)
	}
	return out, err
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// RunAllSettlements runs RunSettlement for every active merchant on a daily schedule.
// It returns how many settlements were created. One merchant's error never blocks the rest.
func (s *Service) RunAllSettlements(ctx context.Context, day time.Time) (int, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM merchants WHERE status='active' AND settlement_schedule='daily' ORDER BY id`)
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
		p, err := s.RunSettlement(ctx, id, day)
		if err != nil {
			s.Log.Error("settlement failed", "merchant", id, "err", err)
			continue
		}
		if p != nil {
			n++
		}
	}
	return n, nil
}

// Settlements lists a merchant's settlements, newest first, with the payout's status.
func (s *Service) Settlements(ctx context.Context, merchantID string, limit int) ([]Settlement, error) {
	rows, err := s.DB.QueryContext(ctx, `
		SELECT st.id, st.currency, st.period_date::text, st.amount, st.payment_id, COALESCE(p.status,''), st.created_at
		  FROM settlements st LEFT JOIN payments p ON p.id = st.payment_id
		 WHERE st.merchant_id=$1 ORDER BY st.period_date DESC, st.created_at DESC LIMIT $2`, merchantID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Settlement{}
	for rows.Next() {
		var x Settlement
		var pid sql.NullString
		if err := rows.Scan(&x.ID, &x.Currency, &x.PeriodDate, &x.Amount, &pid, &x.Status, &x.CreatedAt); err != nil {
			return nil, err
		}
		if pid.Valid {
			x.PaymentID = &pid.String
		}
		out = append(out, x)
	}
	return out, rows.Err()
}
