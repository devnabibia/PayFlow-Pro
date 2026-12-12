package payments

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/example/payflow/internal/db"
	"github.com/example/payflow/internal/idempotency"
	"github.com/example/payflow/internal/ledger"
	"github.com/example/payflow/internal/metrics"
	"github.com/example/payflow/internal/monitoring"
	"github.com/example/payflow/internal/pricing"
)

// merchantInfo is the slice of a merchant row that payment creation depends on.
type merchantInfo struct {
	Status     string
	PlanID     string
	Monitoring []byte
	AutoRefund bool
}

// loadMerchantTx reads the merchant with FOR SHARE: a concurrent suspension (an UPDATE)
// waits for in-flight creations, and creations started after it see the new status.
func loadMerchantTx(ctx context.Context, tx *sql.Tx, id string) (merchantInfo, error) {
	var m merchantInfo
	err := tx.QueryRowContext(ctx, `
		SELECT status, plan_id, monitoring_config, auto_refund_duplicates
		  FROM merchants WHERE id=$1 FOR SHARE`, id).Scan(&m.Status, &m.PlanID, &m.Monitoring, &m.AutoRefund)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	if err != nil {
		return m, err
	}
	if m.Status != "active" {
		return m, fmt.Errorf("%w: status is %q", ErrMerchantNotActive, m.Status)
	}
	return m, nil
}

// idempotent runs work exactly once per (merchant, key): it replays the stored response
// for repeats and fails with ErrIdempotencyMismatch if the same key arrives with a
// different request. work runs in the same DB transaction that claims the key and stores
// the response, so the effect and its idempotency record commit (or roll back) together.
func (s *Service) idempotent(ctx context.Context, merchantID, key, hash string,
	work func(tx *sql.Tx) (body []byte, resourceID string, err error)) (*CreateResult, error) {

	// Fast path: Redis remembers completed responses. Misses and errors fall through.
	cacheKey := "idem:" + merchantID + ":" + key
	if b, ok := s.Cache.Get(ctx, cacheKey); ok {
		var rec idempotency.Record
		if json.Unmarshal(b, &rec) == nil {
			if rec.RequestHash != hash {
				return nil, ErrIdempotencyMismatch
			}
			metrics.Default.Inc("payflow_idempotent_replays_total", "source", "redis")
			return &CreateResult{Status: rec.Status, Body: rec.Body, Replayed: true}, nil
		}
	}

	var res *CreateResult
	err := db.InTx(ctx, s.DB, func(tx *sql.Tx) error {
		res = nil
		existing, err := idempotency.Claim(ctx, tx, merchantID, key, hash)
		if err != nil {
			return err
		}
		if existing != nil {
			res = &CreateResult{Status: existing.Status, Body: existing.Body, Replayed: true}
			return nil
		}
		body, id, err := work(tx)
		if err != nil {
			return err // rolls back, so the key is NOT consumed
		}
		if err := idempotency.Complete(ctx, tx, merchantID, key, 202, body, id); err != nil {
			return err
		}
		res = &CreateResult{Status: 202, Body: body}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if res.Replayed {
		metrics.Default.Inc("payflow_idempotent_replays_total", "source", "postgres")
	} else if b, err := json.Marshal(idempotency.Record{RequestHash: hash, Status: res.Status, Body: res.Body}); err == nil {
		s.Cache.Set(ctx, cacheKey, b, 24*time.Hour)
	}
	return res, nil
}

type newPayment struct {
	MerchantID, Kind, Provider, Currency, Destination, Reference, Description, Origin, PlanID string
	Amount, Fee                                                                               int64
	ParentID                                                                                  *string
}

// insertPaymentTx inserts the payment, its first audit event and its ledger accounts, and
// for outgoing kinds (payout/refund) reserves the funds. Everything is in the caller's tx.
func (s *Service) insertPaymentTx(ctx context.Context, tx *sql.Tx, n newPayment) (*Payment, error) {
	if n.Origin == "" {
		n.Origin = OriginAPI
	}
	p, err := scanPayment(tx.QueryRowContext(ctx, `
		INSERT INTO payments (merchant_id, kind, provider, amount, fee, currency, destination, reference,
		                      description, status, parent_payment_id, plan_id, origin)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,'pending',$10,$11,$12) RETURNING `+paymentCols,
		n.MerchantID, n.Kind, n.Provider, n.Amount, n.Fee, n.Currency, n.Destination, n.Reference,
		n.Description, n.ParentID, n.PlanID, n.Origin))
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO payment_events (payment_id, to_status, reason) VALUES ($1,'pending','created')`, p.ID); err != nil {
		return nil, err
	}
	if err := ensureAccounts(ctx, tx, p); err != nil {
		return nil, err
	}
	if outgoing(p.Kind) {
		if err := postHold(ctx, tx, p); err != nil {
			return nil, err // insufficient funds => nothing is created, key is not consumed
		}
	}
	return p, nil
}

func outgoing(k Kind) bool { return k == KindPayout || k == KindRefund }

// Create accepts a collection or payout exactly once per (merchant, idempotency key).
//
// One DB transaction: claim the key -> check the merchant is active -> price the payment
// from the merchant's plan -> run risk rules -> insert the payment (+ funds hold for
// payouts) -> store the response against the key. Either all of it commits or none does.
// The provider is never called here; the initiator worker does that, so a crash at any
// point can't leave a payment half-created.
func (s *Service) Create(ctx context.Context, merchantID, key string, req CreateRequest) (*CreateResult, error) {
	if err := s.validate(req); err != nil {
		return nil, err
	}
	hash, err := idempotency.Hash(req)
	if err != nil {
		return nil, err
	}

	var blocked *monitoring.Decision
	res, err := s.idempotent(ctx, merchantID, key, hash, func(tx *sql.Tx) ([]byte, string, error) {
		blocked = nil
		m, err := loadMerchantTx(ctx, tx, merchantID)
		if err != nil {
			return nil, "", err
		}
		plan, err := pricing.ByID(ctx, tx, m.PlanID)
		if err != nil {
			return nil, "", err
		}
		fee := plan.Quote(req.Provider, string(req.Kind), req.Amount)

		cfg, err := monitoring.Merge(monitoring.Defaults(), m.Monitoring)
		if err != nil {
			cfg = monitoring.Defaults() // a malformed override must not stop payments
			s.Log.Error("ignoring invalid monitoring_config", "merchant", merchantID, "err", err)
		}
		decision, err := monitoring.Evaluate(ctx, tx, cfg, monitoring.Facts{
			MerchantID: merchantID, Kind: string(req.Kind), Provider: req.Provider,
			Destination: req.Destination, Amount: req.Amount})
		if err != nil {
			return nil, "", err
		}
		if decision.Blocked {
			blocked = &decision
			return nil, "", fmt.Errorf("%w: %s", ErrRiskBlocked, decision.BlockReason)
		}

		p, err := s.insertPaymentTx(ctx, tx, newPayment{
			MerchantID: merchantID, Kind: string(req.Kind), Provider: req.Provider, Currency: req.Currency,
			Destination: req.Destination, Reference: req.Reference, Description: req.Description,
			Amount: req.Amount, Fee: fee, PlanID: plan.ID})
		if err != nil {
			return nil, "", err
		}
		if err := monitoring.Record(ctx, tx, merchantID, p.ID, decision.Alerts); err != nil {
			return nil, "", err
		}
		body, err := json.Marshal(p)
		return body, p.ID, err
	})
	if blocked != nil && errors.Is(err, ErrRiskBlocked) {
		// The payment was rolled back; keep the evidence of why in its own transaction.
		if rerr := monitoring.Record(ctx, s.DB, merchantID, "", blocked.Alerts); rerr != nil {
			s.Log.Error("recording blocked-payment alert failed", "err", rerr)
		}
		for _, a := range blocked.Alerts {
			metrics.Default.Inc("payflow_monitoring_alerts_total", "rule", a.Rule, "action", a.Action)
		}
	}
	if err != nil {
		return nil, err
	}
	if !res.Replayed {
		metrics.Default.Inc("payflow_payments_created_total", "kind", string(req.Kind), "provider", req.Provider)
	}
	return res, nil
}

// RefundRequest is the body of POST /v1/payments/{id}/refunds.
type RefundRequest struct {
	Amount int64  `json:"amount,omitempty"` // minor units; 0 = refund everything still refundable
	Reason string `json:"reason,omitempty"`
}

// Refund returns money to the customer who made a collection: a payout back to the
// payer's own M-Pesa number / account on the same rail. Partial and repeated refunds are
// allowed up to the original amount. The funds are reserved from the merchant's balance
// immediately; if the provider fails the refund, the reservation is released.
// Fees on the original collection are not refunded (see auto-refund for duplicates).
func (s *Service) Refund(ctx context.Context, merchantID, paymentID, key string, req RefundRequest) (*CreateResult, error) {
	if req.Amount < 0 {
		return nil, invalid("amount must be positive (or omitted to refund the remainder)")
	}
	if len(req.Reason) > 140 {
		return nil, invalid("reason too long (max 140)")
	}
	hash, err := idempotency.Hash(struct {
		P string
		R RefundRequest
	}{paymentID, req})
	if err != nil {
		return nil, err
	}
	return s.idempotent(ctx, merchantID, key, hash, func(tx *sql.Tx) ([]byte, string, error) {
		if _, err := loadMerchantTx(ctx, tx, merchantID); err != nil {
			return nil, "", err
		}
		parent, err := scanPayment(tx.QueryRowContext(ctx,
			`SELECT `+paymentCols+` FROM payments WHERE id::text=$1 AND merchant_id=$2 FOR UPDATE`, paymentID, merchantID))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, "", ErrNotFound
		}
		if err != nil {
			return nil, "", err
		}
		r, err := s.refundTx(ctx, tx, parent, req.Amount, req.Reason, OriginAPI)
		if err != nil {
			return nil, "", err
		}
		body, err := json.Marshal(r)
		return body, r.ID, err
	})
}

// refundTx creates a refund payment for a locked parent. amount 0 means the remainder.
// For origin auto_duplicate the platform also gives the collection fee back to the
// merchant: the customer paid twice, so the platform must not profit from the duplicate.
func (s *Service) refundTx(ctx context.Context, tx *sql.Tx, parent *Payment, amount int64, reason, origin string) (*Payment, error) {
	if parent.Kind != KindCollection {
		return nil, fmt.Errorf("%w: only collections can be refunded", ErrNotRefundable)
	}
	if parent.Status != StatusSucceeded {
		return nil, fmt.Errorf("%w: payment is %s", ErrNotRefundable, parent.Status)
	}
	remaining := parent.Amount - parent.RefundedAmount
	if amount == 0 {
		amount = remaining
	}
	if amount <= 0 || amount > remaining {
		return nil, fmt.Errorf("%w: %d requested, %d refundable", ErrRefundExceeds, amount, remaining)
	}
	prov, ok := s.Providers[parent.Provider]
	if !ok {
		return nil, ErrUnknownProvider
	}
	if err := prov.Validate("payout", amount, parent.Destination); err != nil {
		return nil, invalid("this payment cannot be refunded automatically: %s", err.Error())
	}
	plan, err := pricing.ByID(ctx, tx, orDefault(deref(parent.PlanID), "standard"))
	if err != nil {
		return nil, err
	}
	var fee int64
	if origin == OriginAPI {
		fee = plan.Quote(parent.Provider, string(KindRefund), amount)
	}

	if _, err := tx.ExecContext(ctx, `UPDATE payments SET refunded_amount = refunded_amount + $2, updated_at=now() WHERE id=$1`,
		parent.ID, amount); err != nil {
		return nil, err
	}
	parent.RefundedAmount += amount

	desc := reason
	if desc == "" {
		desc = "refund of " + parent.ID
	}
	if origin == OriginAutoDuplicate && parent.Fee > 0 {
		if err := ensureAccounts(ctx, tx, parent); err != nil {
			return nil, err
		}
		if _, err := ledger.Post(ctx, tx, ledger.Posting{
			Reference: "payment:" + parent.ID + ":fee-return", Description: "fee returned: duplicate payment", Currency: parent.Currency,
			Entries: []ledger.Entry{
				{Account: feesCode(parent.Currency), Amount: parent.Fee},
				{Account: walletCode(parent.MerchantID, parent.Currency), Amount: -parent.Fee},
			}}); err != nil {
			return nil, err
		}
	}
	pid := parent.ID
	return s.insertPaymentTx(ctx, tx, newPayment{
		MerchantID: parent.MerchantID, Kind: string(KindRefund), Provider: parent.Provider, Currency: parent.Currency,
		Destination: parent.Destination, Reference: parent.Reference, Description: desc, Origin: origin,
		Amount: amount, Fee: fee, ParentID: &pid, PlanID: plan.ID})
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// maybeAutoRefundDuplicate runs when a collection settles. If the merchant enabled it and
// an earlier collection with the same reference and payer succeeded within 30 minutes, the
// customer has paid the same invoice twice: refund the LATER one automatically. The later
// one is decided by (settled_at, id) so that two racing settlements cannot both refund,
// and a unique index allows at most one automatic refund per parent.
func (s *Service) maybeAutoRefundDuplicate(ctx context.Context, tx *sql.Tx, p *Payment) {
	if p.Kind != KindCollection || p.Reference == "" || p.Origin != OriginAPI || p.SettledAt == nil {
		return
	}
	var enabled bool
	if err := tx.QueryRowContext(ctx, `SELECT auto_refund_duplicates FROM merchants WHERE id=$1`, p.MerchantID).Scan(&enabled); err != nil || !enabled {
		return
	}
	var earlier string
	err := tx.QueryRowContext(ctx, `
		SELECT id FROM payments
		 WHERE merchant_id=$1 AND reference=$2 AND destination=$3 AND kind='collection'
		   AND status='succeeded' AND id <> $4 AND refunded_amount = 0
		   AND (settled_at, id) < ($5, $4::uuid) AND settled_at > $5::timestamptz - interval '30 minutes'
		 LIMIT 1`, p.MerchantID, p.Reference, p.Destination, p.ID, *p.SettledAt).Scan(&earlier)
	if err != nil {
		return // none found (or lookup failed): nothing to do
	}
	// A failure here must never undo the settlement itself, so isolate it in a savepoint.
	if _, err := tx.ExecContext(ctx, `SAVEPOINT auto_refund`); err != nil {
		return
	}
	if _, err := s.refundTx(ctx, tx, p, 0, "automatic refund: duplicate of payment "+earlier, OriginAutoDuplicate); err != nil {
		tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT auto_refund`)
		s.Log.Warn("automatic duplicate refund failed", "payment", p.ID, "err", err)
		return
	}
	tx.ExecContext(ctx, `RELEASE SAVEPOINT auto_refund`)
	metrics.Default.Inc("payflow_auto_refunds_total", "reason", "duplicate")
	s.Log.Info("duplicate payment detected; refund created", "payment", p.ID, "duplicate_of", earlier)
}
