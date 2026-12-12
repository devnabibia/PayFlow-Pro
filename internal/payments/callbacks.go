package payments

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/example/payflow/internal/db"
	"github.com/example/payflow/internal/metrics"
	"github.com/example/payflow/internal/provider"
	"github.com/example/payflow/internal/recon"
)

// Outcome is a provider's final word on a transaction, whether it arrived as a
// callback or was fetched by polling the provider's status API.
type Outcome struct {
	Provider string
	Ref      string
	Status   provider.TxStatus // succeeded | failed
	Receipt  string
	Amount   int64 // minor units, 0 if the source didn't include it
	Reason   string
	Source   string // "callback" | "query"
}

// Results of ApplyOutcome, stored on the inbox row for auditing.
const (
	ResultApplied   = "applied"
	ResultDuplicate = "duplicate"       // already in that final state: no-op
	ResultConflict  = "conflict"        // contradicts our final state: discrepancy raised
	ResultMismatch  = "amount_mismatch" // amount differs from what we asked for: discrepancy raised
	ResultIgnored   = "ignored"         // non-final status
)

// HandleCallback persists the raw callback FIRST (inbox pattern) and then tries to
// apply it. If applying fails or the payment isn't known yet (the callback beat our
// own bookkeeping), the stored row is retried by the replayer, so nothing is lost
// even though providers like Daraja never retry.
func (s *Service) HandleCallback(ctx context.Context, providerName string, raw []byte, cb provider.Callback) error {
	var id int64
	if err := s.DB.QueryRowContext(ctx, `
		INSERT INTO provider_callbacks (provider, provider_ref, status, receipt, amount, reason, raw)
		VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING id`,
		providerName, cb.Ref, string(cb.Status), cb.Receipt, cb.Amount, cb.Reason, string(raw)).Scan(&id); err != nil {
		return err // we could not even persist it: tell the provider to retry (5xx)
	}
	s.processInbox(ctx, id, Outcome{
		Provider: providerName, Ref: cb.Ref, Status: cb.Status, Receipt: cb.Receipt,
		Amount: cb.Amount, Reason: cb.Reason, Source: "callback",
	})
	return nil
}

func (s *Service) processInbox(ctx context.Context, id int64, o Outcome) {
	res, err := s.ApplyOutcome(ctx, o)
	switch {
	case errors.Is(err, ErrUnknownPayment):
		metrics.Default.Inc("payflow_callbacks_total", "provider", o.Provider, "result", "unknown_payment")
		s.Log.Info("callback for unknown reference, will retry", "provider", o.Provider, "ref", o.Ref)
		return
	case err != nil:
		metrics.Default.Inc("payflow_callbacks_total", "provider", o.Provider, "result", "error")
		s.Log.Error("applying callback failed, will retry", "provider", o.Provider, "ref", o.Ref, "err", err)
		return
	}
	metrics.Default.Inc("payflow_callbacks_total", "provider", o.Provider, "result", res)
	if _, err := s.DB.ExecContext(ctx,
		`UPDATE provider_callbacks SET processed_at=now(), result=$2 WHERE id=$1`, id, res); err != nil {
		s.Log.Error("marking callback processed failed", "id", id, "err", err)
	}
}

// ReplayCallbacks re-applies unprocessed inbox rows (optionally only for one ref).
func (s *Service) ReplayCallbacks(ctx context.Context, providerName, ref string) error {
	rows, err := s.DB.QueryContext(ctx, `
		SELECT id, provider, provider_ref, status, receipt, amount, reason FROM provider_callbacks
		 WHERE processed_at IS NULL AND received_at > now() - interval '24 hours'
		   AND ($1 = '' OR (provider=$1 AND provider_ref=$2))
		 ORDER BY id LIMIT 100`, providerName, ref)
	if err != nil {
		return err
	}
	type row struct {
		id int64
		o  Outcome
	}
	var todo []row
	for rows.Next() {
		var r row
		var st string
		if err := rows.Scan(&r.id, &r.o.Provider, &r.o.Ref, &st, &r.o.Receipt, &r.o.Amount, &r.o.Reason); err != nil {
			rows.Close()
			return err
		}
		r.o.Status, r.o.Source = provider.TxStatus(st), "callback"
		todo = append(todo, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range todo {
		s.processInbox(ctx, r.id, r.o)
	}
	return nil
}

// ApplyOutcome is idempotent: applying the same outcome any number of times, in any
// order relative to other outcomes for the same payment, converges on one result.
func (s *Service) ApplyOutcome(ctx context.Context, o Outcome) (string, error) {
	if o.Status != provider.StatusSucceeded && o.Status != provider.StatusFailed {
		return ResultIgnored, nil
	}
	var result string
	err := db.InTx(ctx, s.DB, func(tx *sql.Tx) error {
		p, err := scanPayment(tx.QueryRowContext(ctx, `
			SELECT `+paymentCols+` FROM payments WHERE provider=$1 AND provider_ref=$2 FOR UPDATE`,
			o.Provider, o.Ref))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUnknownPayment
		}
		if err != nil {
			return err
		}
		result, err = s.applyLocked(ctx, tx, p, o)
		return err
	})
	if err == nil && result == ResultApplied {
		s.Log.Info("payment settled by provider", "ref", o.Ref, "status", o.Status, "source", o.Source)
	}
	return result, err
}

func (s *Service) applyLocked(ctx context.Context, tx *sql.Tx, p *Payment, o Outcome) (string, error) {
	want := StatusFailed
	if o.Status == provider.StatusSucceeded {
		want = StatusSucceeded
	}

	if IsTerminal(p.Status) {
		switch {
		case p.Status == want || (p.Status == StatusReversed && want == StatusSucceeded):
			return ResultDuplicate, nil // the usual duplicate-callback case
		case p.Status == StatusFailed && want == StatusSucceeded:
			return ResultConflict, s.flag(ctx, tx, p, recon.LateSuccessAfterFail,
				"provider reports success for a payment we already failed: money may have moved", o.Amount)
		default:
			return ResultConflict, s.flag(ctx, tx, p, recon.FailureAfterSuccess,
				"provider reports failure for a payment we already settled", o.Amount)
		}
	}

	// A payment that is still 'pending' has no provider_ref, so it can't be matched
	// here; reaching this point means status is 'processing'.
	if want == StatusSucceeded {
		if o.Amount > 0 && o.Amount != p.Amount {
			// Park it: pushing next_action_at out stops the status poller from
			// settling it later from a query result that carries no amount.
			if _, err := tx.ExecContext(ctx,
				`UPDATE payments SET next_action_at = now() + interval '365 days' WHERE id=$1`, p.ID); err != nil {
				return "", err
			}
			return ResultMismatch, s.flag(ctx, tx, p, recon.CallbackAmountMismatch,
				fmt.Sprintf("callback amount %d != requested %d; left in processing for manual review", o.Amount, p.Amount), o.Amount)
		}
		return ResultApplied, s.transition(ctx, tx, p, StatusSucceeded, "provider confirmed ("+o.Source+")", o.Receipt)
	}
	return ResultApplied, s.transition(ctx, tx, p, StatusFailed, orDefault(o.Reason, "provider reported failure"), "")
}
