// Package recon compares PayFlow's own records (payments + ledger) against what
// the payment provider says happened, and records every difference as a discrepancy.
//
// Findings are de-duplicated on (provider, kind, subject), so re-running a window
// never spams the table; an operator marks a row resolved once handled.
package recon

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/lib/pq"

	"github.com/example/payflow/internal/ledger"
	"github.com/example/payflow/internal/provider"
)

// Discrepancy kinds.
const (
	MissingAtProvider      = "missing_at_provider"      // we say succeeded, provider has no record
	MissingInLedger        = "missing_in_ledger"        // provider has money movement we don't know about
	AmountMismatch         = "amount_mismatch"          // both sides know it, amounts differ
	StatusMismatch         = "status_mismatch"          // provider settled it but we say failed/pending
	DuplicateAtProvider    = "duplicate_at_provider"    // provider lists the same ref more than once
	CallbackAmountMismatch = "callback_amount_mismatch" // raised live by the callback handler
	LateSuccessAfterFail   = "late_success_after_failure"
	FailureAfterSuccess    = "failure_after_success"
	StuckProcessing        = "stuck_processing"
	AmbiguousInitiation    = "ambiguous_initiation" // request may have reached the provider; money may have moved
	LedgerInvariant        = "ledger_invariant"
)

type Discrepancy struct {
	ID             int64     `json:"id"`
	RunID          *int64    `json:"run_id,omitempty"`
	Provider       string    `json:"provider"`
	Kind           string    `json:"kind"`
	Subject        string    `json:"subject"`
	PaymentID      *string   `json:"payment_id,omitempty"`
	ProviderRef    *string   `json:"provider_ref,omitempty"`
	LedgerAmount   *int64    `json:"ledger_amount,omitempty"`
	ProviderAmount *int64    `json:"provider_amount,omitempty"`
	Detail         string    `json:"detail"`
	Resolved       bool      `json:"resolved"`
	CreatedAt      time.Time `json:"created_at"`
}

type execer interface {
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
}

// Flag records a discrepancy. It returns true if it was new.
func Flag(ctx context.Context, e execer, d Discrepancy) (bool, error) {
	res, err := e.ExecContext(ctx, `
		INSERT INTO discrepancies (run_id, provider, kind, subject, payment_id, provider_ref,
		                           ledger_amount, provider_amount, detail)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT (provider, kind, subject) DO NOTHING`,
		d.RunID, d.Provider, d.Kind, d.Subject, d.PaymentID, d.ProviderRef,
		d.LedgerAmount, d.ProviderAmount, d.Detail)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

type Service struct {
	DB        *sql.DB
	Providers map[string]provider.Provider
}

type Line struct {
	Ref        string    `json:"ref"`
	Receipt    string    `json:"receipt"`
	Amount     int64     `json:"amount"`
	Currency   string    `json:"currency"`
	OccurredAt time.Time `json:"occurred_at"`
}

// IngestStatement stores a provider statement batch. Re-uploading the same batch id
// is a no-op (unique on provider+batch+line number).
func (s *Service) IngestStatement(ctx context.Context, providerName, batch string, lines []Line) (int, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	inserted := 0
	for i, l := range lines {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO statement_lines (provider, batch, line_no, provider_ref, receipt, amount, currency, occurred_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT (provider, batch, line_no) DO NOTHING`,
			providerName, batch, i, l.Ref, l.Receipt, l.Amount, l.Currency, l.OccurredAt)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		inserted += int(n)
	}
	return inserted, tx.Commit()
}

type Report struct {
	RunID            int64         `json:"run_id"`
	Provider         string        `json:"provider"`
	WindowStart      time.Time     `json:"window_start"`
	WindowEnd        time.Time     `json:"window_end"`
	PaymentsChecked  int           `json:"payments_checked"`
	LinesChecked     int           `json:"lines_checked"`
	NewDiscrepancies int           `json:"new_discrepancies"`
	LedgerOK         bool          `json:"ledger_ok"`
	LedgerViolations []string      `json:"ledger_violations,omitempty"`
	Found            []Discrepancy `json:"found"`
}

// Run reconciles one provider over [from,to). Payments settled in the last `grace`
// of the window are not required to be on the statement yet (statements lag).
func (s *Service) Run(ctx context.Context, providerName string, from, to time.Time, grace time.Duration) (*Report, error) {
	p, ok := s.Providers[providerName]
	if !ok {
		return nil, fmt.Errorf("unknown provider %q", providerName)
	}
	rep := &Report{Provider: providerName, WindowStart: from, WindowEnd: to, Found: []Discrepancy{}}

	if f, ok := p.(provider.StatementFetcher); ok {
		lines, err := f.FetchStatement(ctx, from, to)
		if err != nil {
			return nil, fmt.Errorf("fetch statement: %w", err)
		}
		ls := make([]Line, len(lines))
		for i, l := range lines {
			ls[i] = Line{Ref: l.Ref, Receipt: l.Receipt, Amount: l.Amount, Currency: l.Currency, OccurredAt: l.OccurredAt}
		}
		if err := s.replaceFetched(ctx, providerName, from, to, ls); err != nil {
			return nil, err
		}
	}

	if err := s.DB.QueryRowContext(ctx, `
		INSERT INTO recon_runs (provider, window_start, window_end) VALUES ($1,$2,$3) RETURNING id`,
		providerName, from, to).Scan(&rep.RunID); err != nil {
		return nil, err
	}
	flag := func(d Discrepancy) error {
		d.Provider, d.RunID = providerName, &rep.RunID
		isNew, err := Flag(ctx, s.DB, d)
		if isNew {
			rep.NewDiscrepancies++
			rep.Found = append(rep.Found, d)
		}
		return err
	}

	// 1. Statement lines in the window, grouped by provider ref.
	type agg struct {
		count  int
		amount int64
	}
	stmt := map[string]*agg{}
	rows, err := s.DB.QueryContext(ctx, `
		SELECT provider_ref, amount FROM statement_lines
		 WHERE provider=$1 AND occurred_at >= $2 AND occurred_at < $3 ORDER BY id`, providerName, from, to)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var ref string
		var amt int64
		if err := rows.Scan(&ref, &amt); err != nil {
			rows.Close()
			return nil, err
		}
		a := stmt[ref]
		if a == nil {
			a = &agg{amount: amt}
			stmt[ref] = a
		}
		a.count++
		rep.LinesChecked++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 2. Look up our payments for those refs.
	type pay struct {
		id     string
		status string
		amount int64
	}
	byRef := map[string]pay{}
	if len(stmt) > 0 {
		refs := make([]string, 0, len(stmt))
		for r := range stmt {
			refs = append(refs, r)
		}
		prow, err := s.DB.QueryContext(ctx, `
			SELECT provider_ref, id, status, amount FROM payments
			 WHERE provider=$1 AND provider_ref = ANY($2)`, providerName, pq.Array(refs))
		if err != nil {
			return nil, err
		}
		for prow.Next() {
			var ref string
			var x pay
			if err := prow.Scan(&ref, &x.id, &x.status, &x.amount); err != nil {
				prow.Close()
				return nil, err
			}
			byRef[ref] = x
		}
		prow.Close()
		if err := prow.Err(); err != nil {
			return nil, err
		}
	}

	for ref, a := range stmt {
		ref := ref
		refp := &ref
		amt := a.amount
		x, known := byRef[ref]
		if a.count > 1 {
			if err := flag(Discrepancy{Kind: DuplicateAtProvider, Subject: ref, ProviderRef: refp, ProviderAmount: &amt,
				Detail: fmt.Sprintf("provider statement lists %d lines for this reference", a.count)}); err != nil {
				return nil, err
			}
		}
		if !known {
			if err := flag(Discrepancy{Kind: MissingInLedger, Subject: ref, ProviderRef: refp, ProviderAmount: &amt,
				Detail: "provider moved money for a reference we have no payment for"}); err != nil {
				return nil, err
			}
			continue
		}
		pid, lamt := x.id, x.amount
		if x.status != "succeeded" && x.status != "reversed" {
			if err := flag(Discrepancy{Kind: StatusMismatch, Subject: ref, PaymentID: &pid, ProviderRef: refp,
				LedgerAmount: &lamt, ProviderAmount: &amt,
				Detail: fmt.Sprintf("provider settled this payment but our status is %q", x.status)}); err != nil {
				return nil, err
			}
		}
		if x.amount != a.amount {
			if err := flag(Discrepancy{Kind: AmountMismatch, Subject: ref, PaymentID: &pid, ProviderRef: refp,
				LedgerAmount: &lamt, ProviderAmount: &amt,
				Detail: fmt.Sprintf("ledger amount %d != provider amount %d", x.amount, a.amount)}); err != nil {
				return nil, err
			}
		}
	}

	// 3. Payments we consider settled in the window that the provider never listed.
	prow, err := s.DB.QueryContext(ctx, `
		SELECT id, provider_ref, amount FROM payments
		 WHERE provider=$1 AND provider_ref IS NOT NULL AND status IN ('succeeded','reversed')
		   AND settled_at >= $2 AND settled_at < $3`, providerName, from, to.Add(-grace))
	if err != nil {
		return nil, err
	}
	type cand struct {
		id, ref string
		amount  int64
	}
	var cands []cand
	for prow.Next() {
		var c cand
		if err := prow.Scan(&c.id, &c.ref, &c.amount); err != nil {
			prow.Close()
			return nil, err
		}
		cands = append(cands, c)
	}
	prow.Close()
	if err := prow.Err(); err != nil {
		return nil, err
	}
	rep.PaymentsChecked = len(cands)
	for _, c := range cands {
		var n int
		// Match against the provider's lines regardless of timestamp skew.
		if err := s.DB.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM statement_lines WHERE provider=$1 AND provider_ref=$2`,
			providerName, c.ref).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			id, ref, amt := c.id, c.ref, c.amount
			if err := flag(Discrepancy{Kind: MissingAtProvider, Subject: id, PaymentID: &id, ProviderRef: &ref,
				LedgerAmount: &amt, Detail: "payment is settled in our ledger but absent from the provider statement"}); err != nil {
				return nil, err
			}
		}
	}

	// 4. Whole-ledger invariants.
	viol, err := ledger.VerifyInvariants(ctx, s.DB)
	if err != nil {
		return nil, err
	}
	rep.LedgerOK = len(viol) == 0
	rep.LedgerViolations = viol
	for i, v := range viol {
		if err := flag(Discrepancy{Kind: LedgerInvariant, Subject: fmt.Sprintf("%d:%s", i, v), Detail: v}); err != nil {
			return nil, err
		}
	}

	_, err = s.DB.ExecContext(ctx, `
		UPDATE recon_runs SET payments_checked=$2, lines_checked=$3, new_discrepancies=$4,
		       ledger_ok=$5, finished_at=now() WHERE id=$1`,
		rep.RunID, rep.PaymentsChecked, rep.LinesChecked, rep.NewDiscrepancies, rep.LedgerOK)
	return rep, err
}

// List returns discrepancies, newest first.
func (s *Service) List(ctx context.Context, providerName string, includeResolved bool, limit int) ([]Discrepancy, error) {
	rows, err := s.DB.QueryContext(ctx, `
		SELECT id, run_id, provider, kind, subject, payment_id, provider_ref, ledger_amount,
		       provider_amount, detail, resolved, created_at
		  FROM discrepancies
		 WHERE ($1 = '' OR provider=$1) AND ($2 OR NOT resolved)
		 ORDER BY id DESC LIMIT $3`, providerName, includeResolved, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Discrepancy{}
	for rows.Next() {
		var d Discrepancy
		var rid sql.NullInt64
		var pid, ref sql.NullString
		var la, pa sql.NullInt64
		if err := rows.Scan(&d.ID, &rid, &d.Provider, &d.Kind, &d.Subject, &pid, &ref, &la, &pa,
			&d.Detail, &d.Resolved, &d.CreatedAt); err != nil {
			return nil, err
		}
		if rid.Valid {
			d.RunID = &rid.Int64
		}
		if pid.Valid {
			d.PaymentID = &pid.String
		}
		if ref.Valid {
			d.ProviderRef = &ref.String
		}
		if la.Valid {
			d.LedgerAmount = &la.Int64
		}
		if pa.Valid {
			d.ProviderAmount = &pa.Int64
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Resolve marks a discrepancy as handled.
func (s *Service) Resolve(ctx context.Context, id int64) (bool, error) {
	res, err := s.DB.ExecContext(ctx, `UPDATE discrepancies SET resolved=true WHERE id=$1`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// replaceFetched swaps the API-fetched ("auto:") lines of a window for a fresh
// fetch, so re-running a window (or overlapping windows) can't create phantom
// duplicates. Manually uploaded batches are never touched.
func (s *Service) replaceFetched(ctx context.Context, providerName string, from, to time.Time, lines []Line) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM statement_lines WHERE provider=$1 AND batch LIKE 'auto:%'
		   AND occurred_at >= $2 AND occurred_at < $3`, providerName, from, to); err != nil {
		return err
	}
	batch := fmt.Sprintf("auto:%d-%d", from.UnixNano(), to.UnixNano())
	for i, l := range lines {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO statement_lines (provider, batch, line_no, provider_ref, receipt, amount, currency, occurred_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			providerName, batch, i, l.Ref, l.Receipt, l.Amount, l.Currency, l.OccurredAt); err != nil {
			return err
		}
	}
	return tx.Commit()
}
