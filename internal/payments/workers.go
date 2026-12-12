package payments

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/example/payflow/internal/db"
	"github.com/example/payflow/internal/idempotency"
	"github.com/example/payflow/internal/metrics"
	"github.com/example/payflow/internal/provider"
	"github.com/example/payflow/internal/recon"
)

// RunWorkers starts the initiator, status poller, callback replayer and janitor,
// and blocks until ctx is cancelled. Every worker claims rows with
// FOR UPDATE SKIP LOCKED + a lease, so any number of processes can run them.
func (s *Service) RunWorkers(ctx context.Context) {
	var wg sync.WaitGroup
	loop := func(name string, every time.Duration, fn func(context.Context) (int, error)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				n, err := fn(ctx)
				if err != nil && ctx.Err() == nil {
					s.Log.Error("worker iteration failed", "worker", name, "err", err)
				}
				if n == 0 || err != nil { // idle: wait; busy: go again immediately
					select {
					case <-ctx.Done():
					case <-time.After(every):
					}
				}
			}
		}()
	}
	loop("initiator", s.Cfg.PollInterval, s.InitiateBatch)
	loop("status-poller", time.Second, s.PollStatusBatch)
	loop("callback-replayer", 5*time.Second, func(c context.Context) (int, error) { return 0, s.ReplayCallbacks(c, "", "") })
	loop("janitor", time.Hour, func(c context.Context) (int, error) {
		_, err := idempotency.Purge(c, s.DB, 7*24*time.Hour)
		return 0, err
	})
	wg.Wait()
}

func (s *Service) claim(ctx context.Context, status string, lease time.Duration, limit int) ([]*Payment, error) {
	rows, err := s.DB.QueryContext(ctx, `
		UPDATE payments SET attempts = attempts + 1, next_action_at = now() + make_interval(secs => $1)
		 WHERE id IN (SELECT id FROM payments WHERE status=$2 AND next_action_at <= now()
		               ORDER BY next_action_at LIMIT $3 FOR UPDATE SKIP LOCKED)
		RETURNING `+paymentCols, lease.Seconds(), status, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Payment
	for rows.Next() {
		p, err := scanPayment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// InitiateBatch sends pending payments to their provider. It returns how many it claimed.
func (s *Service) InitiateBatch(ctx context.Context) (int, error) {
	ps, err := s.claim(ctx, "pending", s.Cfg.InitLease, 10)
	if err != nil {
		return 0, err
	}
	var wg sync.WaitGroup
	for _, p := range ps {
		wg.Add(1)
		go func(p *Payment) {
			defer wg.Done()
			s.initiateOne(ctx, p)
		}(p)
	}
	wg.Wait()
	return len(ps), nil
}

func (s *Service) initiateOne(ctx context.Context, p *Payment) {
	log := s.Log.With("payment", p.ID, "provider", p.Provider, "attempt", p.Attempts)
	prov, ok := s.Providers[p.Provider]
	if !ok {
		s.failPayment(ctx, p.ID, "unknown provider")
		return
	}
	if p.Attempts > s.Cfg.MaxInitAttempts {
		s.failPayment(ctx, p.ID, fmt.Sprintf("provider unreachable after %d attempts", p.Attempts-1))
		return
	}

	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req := provider.InitRequest{
		PaymentID: p.ID, Amount: p.Amount, Currency: p.Currency,
		Destination: p.Destination, Reference: p.Reference, Description: p.Description,
	}
	var res provider.InitResult
	var err error
	if p.Kind == KindCollection {
		res, err = prov.Collect(callCtx, req)
	} else {
		res, err = prov.Payout(callCtx, req)
	}

	var rej *provider.RejectedError
	var amb *provider.AmbiguousError
	outcome := "ok"
	switch {
	case errors.As(err, &rej):
		outcome = "rejected"
	case errors.As(err, &amb):
		outcome = "ambiguous"
	case err != nil:
		outcome = "error"
	}
	metrics.Default.Inc("payflow_provider_calls_total", "provider", p.Provider, "kind", string(p.Kind), "result", outcome)
	switch {
	case errors.As(err, &rej):
		log.Info("provider rejected payment", "reason", rej.Reason)
		s.failPayment(ctx, p.ID, rej.Reason)
		return
	case errors.Is(err, provider.ErrUnsupported):
		s.failPayment(ctx, p.ID, "operation not supported by provider")
		return
	case errors.As(err, &amb):
		if idem, ok := prov.(provider.IdempotentInitiator); ok && idem.IdempotentInitiation() {
			log.Warn("ambiguous provider failure; rail is idempotent so retrying", "err", err)
			return
		}
		// The request may have reached the provider. Retrying would risk a second
		// customer prompt / double charge, so stop, tell the merchant, and flag it.
		log.Warn("ambiguous provider failure; not retrying", "err", err)
		s.failAmbiguous(ctx, p, amb)
		return
	case err != nil:
		// Transient: leave it pending. The lease expires and another pass retries.
		// (Retrying after an ambiguous failure can double-initiate on rails with no
		// client-side idempotency; see README "Failure modes".)
		log.Warn("provider call failed, will retry", "err", err)
		return
	}

	err = db.InTx(ctx, s.DB, func(tx *sql.Tx) error {
		cur, err := scanPayment(tx.QueryRowContext(ctx,
			`SELECT `+paymentCols+` FROM payments WHERE id=$1 FOR UPDATE`, p.ID))
		if err != nil {
			return err
		}
		if cur.Status != StatusPending {
			return nil // someone else already moved it
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE payments SET provider_ref=$2,
			       next_action_at = now() + make_interval(secs => $3) WHERE id=$1`,
			p.ID, res.Ref, s.Cfg.FirstStatusWait.Seconds()); err != nil {
			return err
		}
		return s.transition(ctx, tx, cur, StatusProcessing, "sent to provider", "")
	})
	if err != nil {
		log.Error("recording provider ref failed", "ref", res.Ref, "err", err)
		return
	}
	log.Info("payment sent to provider", "ref", res.Ref)
	// The callback may have raced ahead of the line above; apply it now if so.
	if err := s.ReplayCallbacks(ctx, p.Provider, res.Ref); err != nil {
		log.Warn("replaying early callback failed", "err", err)
	}
}

// failAmbiguous fails a payment whose initiation outcome is unknown and raises a
// discrepancy so an operator can check the provider side. The merchant may safely
// create a NEW payment; if the customer was in fact charged, the stray callback lands
// in the inbox unmatched and reconciliation reports missing_in_ledger.
func (s *Service) failAmbiguous(ctx context.Context, p *Payment, amb *provider.AmbiguousError) {
	err := db.InTx(ctx, s.DB, func(tx *sql.Tx) error {
		cur, err := scanPayment(tx.QueryRowContext(ctx,
			`SELECT `+paymentCols+` FROM payments WHERE id=$1 FOR UPDATE`, p.ID))
		if err != nil {
			return err
		}
		if cur.Status != StatusPending {
			return nil
		}
		if err := s.flag(ctx, tx, cur, recon.AmbiguousInitiation,
			"provider request outcome unknown ("+amb.Err.Error()+"); check the provider before retrying", 0); err != nil {
			return err
		}
		return s.transition(ctx, tx, cur, StatusFailed,
			"initiation outcome unknown: request may have reached the provider; not retried to avoid a double charge", "")
	})
	if err != nil {
		s.Log.Error("failing ambiguous payment failed", "payment", p.ID, "err", err)
	}
}

func (s *Service) failPayment(ctx context.Context, id, reason string) {
	err := db.InTx(ctx, s.DB, func(tx *sql.Tx) error {
		p, err := scanPayment(tx.QueryRowContext(ctx,
			`SELECT `+paymentCols+` FROM payments WHERE id=$1 FOR UPDATE`, id))
		if err != nil {
			return err
		}
		if IsTerminal(p.Status) {
			return nil
		}
		return s.transition(ctx, tx, p, StatusFailed, reason, "")
	})
	if err != nil {
		s.Log.Error("failing payment failed", "payment", id, "err", err)
	}
}

// PollStatusBatch is the safety net for callbacks that never arrive: it asks the
// provider about payments that have been 'processing' longer than FirstStatusWait.
func (s *Service) PollStatusBatch(ctx context.Context) (int, error) {
	ps, err := s.claim(ctx, "processing", s.Cfg.StatusLease, 20)
	if err != nil {
		return 0, err
	}
	for _, p := range ps {
		s.pollOne(ctx, p)
	}
	return len(ps), nil
}

func (s *Service) pollOne(ctx context.Context, p *Payment) {
	prov, ok := s.Providers[p.Provider]
	if !ok || p.ProviderRef == nil {
		return
	}
	res, err := prov.Status(ctx, *p.ProviderRef)
	if err != nil {
		s.Log.Warn("status query failed", "payment", p.ID, "err", err)
		return
	}
	switch res.Status {
	case provider.StatusSucceeded, provider.StatusFailed:
		if _, err := s.ApplyOutcome(ctx, Outcome{
			Provider: p.Provider, Ref: *p.ProviderRef, Status: res.Status,
			Receipt: res.Receipt, Amount: res.Amount, Reason: res.Reason, Source: "query",
		}); err != nil {
			s.Log.Error("applying queried status failed", "payment", p.ID, "err", err)
		}
	default: // pending or unknown
		if time.Since(p.CreatedAt) > s.Cfg.StuckAfter {
			ref := *p.ProviderRef
			_, err := recon.Flag(ctx, s.DB, recon.Discrepancy{
				Provider: p.Provider, Kind: recon.StuckProcessing, Subject: p.ID, PaymentID: &p.ID,
				ProviderRef: &ref, LedgerAmount: &p.Amount,
				Detail: fmt.Sprintf("still processing after %s; provider says %q", s.Cfg.StuckAfter, res.Status),
			})
			if err != nil {
				s.Log.Error("flagging stuck payment failed", "payment", p.ID, "err", err)
			}
		}
	}
}
