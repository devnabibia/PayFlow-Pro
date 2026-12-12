// Package pricing turns a merchant's plan into fees. It is the platform's revenue model:
// a per-transaction fee (fixed + percentage, with floor and cap, per provider and kind)
// and an optional monthly subscription. All arithmetic is integer minor units.
package pricing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Rule prices one (provider, kind). Provider "*" matches any provider; an exact
// provider rule always wins over the wildcard.
type Rule struct {
	Provider string `json:"provider"`
	Kind     string `json:"kind"` // collection | payout | refund
	Fixed    int64  `json:"fixed"`
	BPS      int64  `json:"bps"` // basis points: 150 = 1.5%
	Min      int64  `json:"min"`
	Max      int64  `json:"max"` // 0 = no cap
}

type Plan struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Currency    string `json:"currency"`
	MonthlyFee  int64  `json:"monthly_fee"`
	Rules       []Rule `json:"rules"`
	Active      bool   `json:"active"`
}

var ErrInvalidPlan = errors.New("invalid plan")

// Validate rejects plans that could produce negative or absurd fees.
func (p Plan) Validate() error {
	if p.ID == "" || p.Name == "" {
		return fmt.Errorf("%w: id and name are required", ErrInvalidPlan)
	}
	if p.MonthlyFee < 0 {
		return fmt.Errorf("%w: monthly_fee must be >= 0", ErrInvalidPlan)
	}
	if len(p.Rules) == 0 {
		return fmt.Errorf("%w: at least one rule is required", ErrInvalidPlan)
	}
	seen := map[[2]string]bool{}
	for i, r := range p.Rules {
		if r.Kind != "collection" && r.Kind != "payout" && r.Kind != "refund" {
			return fmt.Errorf("%w: rule %d has unknown kind %q", ErrInvalidPlan, i, r.Kind)
		}
		if r.Provider == "" {
			return fmt.Errorf("%w: rule %d needs a provider (or \"*\")", ErrInvalidPlan, i)
		}
		if r.Fixed < 0 || r.BPS < 0 || r.Min < 0 || r.Max < 0 || r.BPS > 10000 {
			return fmt.Errorf("%w: rule %d has a negative value or bps > 10000", ErrInvalidPlan, i)
		}
		if r.Max != 0 && r.Max < r.Min {
			return fmt.Errorf("%w: rule %d max < min", ErrInvalidPlan, i)
		}
		k := [2]string{r.Provider, r.Kind}
		if seen[k] {
			return fmt.Errorf("%w: duplicate rule for %s/%s", ErrInvalidPlan, r.Provider, r.Kind)
		}
		seen[k] = true
	}
	return nil
}

// rule finds the most specific matching rule, or nil.
func (p Plan) rule(provider, kind string) *Rule {
	var wild *Rule
	for i := range p.Rules {
		r := &p.Rules[i]
		if r.Kind != kind {
			continue
		}
		if r.Provider == provider {
			return r
		}
		if r.Provider == "*" {
			wild = r
		}
	}
	return wild
}

// Quote returns the fee for a transaction. For collections the fee can never exceed the
// amount (the merchant is never charged more than the customer paid). No matching rule
// means no fee. Percentage fees round half up.
func (p Plan) Quote(provider, kind string, amount int64) int64 {
	r := p.rule(provider, kind)
	if r == nil || amount <= 0 {
		return 0
	}
	fee := r.Fixed + (amount*r.BPS+5000)/10000
	if fee < r.Min {
		fee = r.Min
	}
	if r.Max > 0 && fee > r.Max {
		fee = r.Max
	}
	if kind == "collection" && fee > amount {
		fee = amount
	}
	return fee
}

// Store loads plans with a short in-process cache (plans change rarely; fees are
// snapshotted onto each payment, so a stale read can only price a new payment with
// the previous plan for a few seconds).
type Store struct {
	DB  *sql.DB
	TTL time.Duration

	mu    sync.Mutex
	cache map[string]cached
}

type cached struct {
	plan Plan
	at   time.Time
}

func NewStore(db *sql.DB) *Store {
	return &Store{DB: db, TTL: 5 * time.Second, cache: map[string]cached{}}
}

type queryRower interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
}

func scanPlan(row *sql.Row) (Plan, error) {
	var p Plan
	var rules []byte
	if err := row.Scan(&p.ID, &p.Name, &p.Description, &p.Currency, &p.MonthlyFee, &rules, &p.Active); err != nil {
		return Plan{}, err
	}
	return p, json.Unmarshal(rules, &p.Rules)
}

const planCols = `id, name, description, currency, monthly_fee, rules, active`

// Get returns a plan by id (cached).
func (s *Store) Get(ctx context.Context, id string) (Plan, error) {
	s.mu.Lock()
	if c, ok := s.cache[id]; ok && time.Since(c.at) < s.TTL {
		s.mu.Unlock()
		return c.plan, nil
	}
	s.mu.Unlock()
	p, err := scanPlan(s.DB.QueryRowContext(ctx, `SELECT `+planCols+` FROM fee_plans WHERE id=$1`, id))
	if err != nil {
		return Plan{}, err
	}
	s.mu.Lock()
	s.cache[id] = cached{p, time.Now()}
	s.mu.Unlock()
	return p, nil
}

// ForMerchant reads the merchant's plan inside the caller's transaction (uncached, so a
// plan change takes effect on the very next payment).
func ForMerchant(ctx context.Context, q queryRower, merchantID string) (Plan, error) {
	return scanPlan(q.QueryRowContext(ctx, `
		SELECT p.id, p.name, p.description, p.currency, p.monthly_fee, p.rules, p.active
		  FROM merchants m JOIN fee_plans p ON p.id = m.plan_id WHERE m.id=$1`, merchantID))
}

// Save creates or replaces a plan.
func (s *Store) Save(ctx context.Context, p Plan) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if p.Currency == "" {
		p.Currency = "KES"
	}
	rules, _ := json.Marshal(p.Rules)
	_, err := s.DB.ExecContext(ctx, `
		INSERT INTO fee_plans (id, name, description, currency, monthly_fee, rules, active)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (id) DO UPDATE SET name=$2, description=$3, currency=$4, monthly_fee=$5,
		       rules=$6, active=$7, updated_at=now()`,
		p.ID, p.Name, p.Description, p.Currency, p.MonthlyFee, rules, p.Active)
	s.mu.Lock()
	delete(s.cache, p.ID)
	s.mu.Unlock()
	return err
}

// List returns all plans.
func (s *Store) List(ctx context.Context) ([]Plan, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+planCols+` FROM fee_plans ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Plan{}
	for rows.Next() {
		var p Plan
		var rules []byte
		if err := rows.Scan(&p.ID, &p.Name, &p.Description, &p.Currency, &p.MonthlyFee, &rules, &p.Active); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(rules, &p.Rules); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ByID reads a plan inside the caller's transaction.
func ByID(ctx context.Context, q queryRower, id string) (Plan, error) {
	return scanPlan(q.QueryRowContext(ctx, `SELECT `+planCols+` FROM fee_plans WHERE id=$1`, id))
}
