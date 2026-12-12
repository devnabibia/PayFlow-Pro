// Package ledger implements an append-only double-entry ledger on Postgres.
//
// Conventions:
//   - amounts are int64 minor units (never floats)
//   - debits are positive, credits are negative; every transaction sums to zero
//   - entries are immutable; corrections are reversing transactions
//   - every posting has a unique Reference, so re-posting the same business
//     event is rejected by the database (ErrDuplicateReference)
//   - account rows are locked in id order to avoid deadlocks
package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/lib/pq"

	"github.com/example/payflow/internal/db"
)

var (
	ErrUnbalanced         = errors.New("ledger: entries do not sum to zero")
	ErrInvalid            = errors.New("ledger: invalid posting")
	ErrDuplicateReference = errors.New("ledger: duplicate reference")
	ErrInsufficientFunds  = errors.New("ledger: insufficient funds")
	ErrUnknownAccount     = errors.New("ledger: unknown account")
	ErrAlreadyReversed    = errors.New("ledger: transaction already reversed")
	ErrNotFound           = errors.New("ledger: transaction not found")
)

type Entry struct {
	Account string // account code
	Amount  int64  // +debit / -credit
}

type Posting struct {
	Reference   string
	Description string
	Currency    string
	Entries     []Entry
	ReversesID  *string
}

type AccountSpec struct {
	Code           string
	Name           string
	Type           string // asset | liability | equity | revenue | expense
	NormalSide     string // D | C
	Currency       string
	AllowOverdraft bool
}

// EnsureAccount creates the account if it does not exist yet.
func EnsureAccount(ctx context.Context, tx *sql.Tx, a AccountSpec) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO accounts (code, name, type, normal_side, currency, allow_overdraft)
		VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (code) DO NOTHING`,
		a.Code, a.Name, a.Type, a.NormalSide, a.Currency, a.AllowOverdraft)
	return err
}

// Normalize merges duplicate accounts, drops zero lines and validates the posting.
func Normalize(p Posting) ([]Entry, error) {
	if p.Reference == "" || p.Currency == "" {
		return nil, fmt.Errorf("%w: reference and currency are required", ErrInvalid)
	}
	sums := map[string]int64{}
	for _, e := range p.Entries {
		if e.Account == "" {
			return nil, fmt.Errorf("%w: empty account", ErrInvalid)
		}
		sums[e.Account] += e.Amount
	}
	out := make([]Entry, 0, len(sums))
	var total int64
	for acc, amt := range sums {
		if amt == 0 {
			continue
		}
		total += amt
		out = append(out, Entry{Account: acc, Amount: amt})
	}
	if len(out) < 2 {
		return nil, fmt.Errorf("%w: need at least two non-zero entries", ErrInvalid)
	}
	if total != 0 {
		return nil, fmt.Errorf("%w (sum=%d)", ErrUnbalanced, total)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Account < out[j].Account })
	return out, nil
}

type account struct {
	id        int64
	code      string
	side      string
	currency  string
	overdraft bool
	balance   int64
}

// Post writes one balanced transaction inside tx and returns its id.
// The caller owns the DB transaction, so a posting commits atomically with
// whatever business state change caused it.
func Post(ctx context.Context, tx *sql.Tx, p Posting) (string, error) {
	entries, err := Normalize(p)
	if err != nil {
		return "", err
	}
	codes := make([]string, len(entries))
	for i, e := range entries {
		codes[i] = e.Account
	}

	// Lock accounts in id order (consistent order => no deadlocks).
	rows, err := tx.QueryContext(ctx, `
		SELECT id, code, normal_side, currency, allow_overdraft, balance
		  FROM accounts WHERE code = ANY($1) ORDER BY id FOR UPDATE`, pq.Array(codes))
	if err != nil {
		return "", err
	}
	accts := map[string]*account{}
	for rows.Next() {
		a := &account{}
		if err := rows.Scan(&a.id, &a.code, &a.side, &a.currency, &a.overdraft, &a.balance); err != nil {
			rows.Close()
			return "", err
		}
		accts[a.code] = a
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}
	for _, c := range codes {
		a, ok := accts[c]
		if !ok {
			return "", fmt.Errorf("%w: %s", ErrUnknownAccount, c)
		}
		if strings.TrimSpace(a.currency) != p.Currency {
			return "", fmt.Errorf("%w: account %s is %s, posting is %s", ErrInvalid, c, a.currency, p.Currency)
		}
	}

	var txID string
	err = tx.QueryRowContext(ctx, `
		INSERT INTO ledger_transactions (reference, description, reverses_id)
		VALUES ($1,$2,$3) ON CONFLICT (reference) DO NOTHING RETURNING id`,
		p.Reference, p.Description, p.ReversesID).Scan(&txID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: %s", ErrDuplicateReference, p.Reference)
	}
	if err != nil {
		if db.IsUniqueViolation(err) { // lost a race on reverses_id
			return "", ErrAlreadyReversed
		}
		return "", err
	}

	for _, e := range entries {
		a := accts[e.Account]
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO ledger_entries (transaction_id, account_id, amount) VALUES ($1,$2,$3)`,
			txID, a.id, e.Amount); err != nil {
			return "", err
		}
		a.balance += e.Amount
		natural := a.balance
		if a.side == "C" {
			natural = -a.balance
		}
		if natural < 0 && !a.overdraft {
			return "", fmt.Errorf("%w: account %s", ErrInsufficientFunds, a.code)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE accounts SET balance=$1 WHERE id=$2`, a.balance, a.id); err != nil {
			return "", err
		}
	}
	return txID, nil
}

// Reverse posts the exact opposite of the transaction with reference originalRef.
func Reverse(ctx context.Context, tx *sql.Tx, originalRef, newRef, description string) (string, error) {
	var origID string
	err := tx.QueryRowContext(ctx, `SELECT id FROM ledger_transactions WHERE reference=$1`, originalRef).Scan(&origID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: %s", ErrNotFound, originalRef)
	}
	if err != nil {
		return "", err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT a.code, a.currency, e.amount FROM ledger_entries e
		  JOIN accounts a ON a.id = e.account_id WHERE e.transaction_id=$1`, origID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	p := Posting{Reference: newRef, Description: description, ReversesID: &origID}
	for rows.Next() {
		var code, cur string
		var amt int64
		if err := rows.Scan(&code, &cur, &amt); err != nil {
			return "", err
		}
		p.Currency = strings.TrimSpace(cur)
		p.Entries = append(p.Entries, Entry{Account: code, Amount: -amt})
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	rows.Close()
	return Post(ctx, tx, p)
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
}

// Balance returns the natural balance of an account (credit-normal accounts are
// reported as positive when they hold credits, e.g. a merchant wallet).
func Balance(ctx context.Context, q rowQuerier, code string) (int64, error) {
	var bal int64
	var side string
	err := q.QueryRowContext(ctx, `SELECT balance, normal_side FROM accounts WHERE code=$1`, code).Scan(&bal, &side)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: %s", ErrUnknownAccount, code)
	}
	if side == "C" {
		bal = -bal
	}
	return bal, err
}

// VerifyInvariants audits the whole ledger and returns a human-readable list of
// violations (empty means healthy). Safe to run at any time.
func VerifyInvariants(ctx context.Context, d *sql.DB) ([]string, error) {
	var out []string

	var total int64
	if err := d.QueryRowContext(ctx, `SELECT COALESCE(SUM(amount),0) FROM ledger_entries`).Scan(&total); err != nil {
		return nil, err
	}
	if total != 0 {
		out = append(out, fmt.Sprintf("global: total debits != total credits (net %d)", total))
	}

	check := func(query string, format func(a string, b, c int64) string) error {
		rows, err := d.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a string
			var b, c int64
			if err := rows.Scan(&a, &b, &c); err != nil {
				return err
			}
			out = append(out, format(a, b, c))
		}
		return rows.Err()
	}
	if err := check(`SELECT transaction_id::text, SUM(amount), 0 FROM ledger_entries
		GROUP BY transaction_id HAVING SUM(amount) <> 0 LIMIT 20`,
		func(a string, b, _ int64) string { return fmt.Sprintf("transaction %s is unbalanced (sum=%d)", a, b) }); err != nil {
		return nil, err
	}
	if err := check(`SELECT a.code, a.balance, COALESCE(s.total,0) FROM accounts a
		LEFT JOIN (SELECT account_id, SUM(amount) total FROM ledger_entries GROUP BY account_id) s
		  ON s.account_id = a.id WHERE a.balance <> COALESCE(s.total,0) LIMIT 20`,
		func(a string, b, c int64) string {
			return fmt.Sprintf("account %s cached balance %d != sum of entries %d", a, b, c)
		}); err != nil {
		return nil, err
	}
	if err := check(`SELECT e.transaction_id::text, COUNT(DISTINCT a.currency), 0 FROM ledger_entries e
		JOIN accounts a ON a.id = e.account_id GROUP BY e.transaction_id
		HAVING COUNT(DISTINCT a.currency) > 1 LIMIT 20`,
		func(a string, b, _ int64) string { return fmt.Sprintf("transaction %s mixes %d currencies", a, b) }); err != nil {
		return nil, err
	}
	return out, nil
}
