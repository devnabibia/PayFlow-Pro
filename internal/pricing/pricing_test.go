package pricing

import (
	"math/rand"
	"testing"
)

func plan(rules ...Rule) Plan { return Plan{ID: "p", Name: "p", Rules: rules} }

func TestQuote(t *testing.T) {
	std := plan(Rule{Provider: "*", Kind: "collection", BPS: 150})
	cases := []struct {
		name     string
		p        Plan
		provider string
		kind     string
		amount   int64
		want     int64
	}{
		{"1.5% of KES 1,500", std, "mpesa", "collection", 150000, 2250},
		{"rounds half up: 0.5 cent", std, "mpesa", "collection", 100, 2},       // 1.5 -> 2
		{"rounds down below half", std, "mpesa", "collection", 133, 2},         // 1.995 -> 2
		{"fractional below half", std, "mpesa", "collection", 100000 / 3, 500}, // 499.995 -> 500
		{"no rule for kind => free", std, "mpesa", "payout", 500000, 0},
		{"zero amount", std, "mpesa", "collection", 0, 0},
		{"fixed + percent", plan(Rule{Provider: "*", Kind: "collection", Fixed: 500, BPS: 100}), "bank", "collection", 1_000_000, 10_500},
		{"floor applies", plan(Rule{Provider: "*", Kind: "collection", BPS: 100, Min: 1000}), "bank", "collection", 20000, 1000},
		{"cap applies", plan(Rule{Provider: "*", Kind: "collection", BPS: 100, Max: 5000}), "bank", "collection", 100_000_000, 5000},
		{"exact provider beats wildcard", plan(
			Rule{Provider: "*", Kind: "collection", BPS: 150},
			Rule{Provider: "bank", Kind: "collection", BPS: 50}), "bank", "collection", 1_000_000, 5000},
		{"wildcard used for other provider", plan(
			Rule{Provider: "*", Kind: "collection", BPS: 150},
			Rule{Provider: "bank", Kind: "collection", BPS: 50}), "mpesa", "collection", 1_000_000, 15000},
		{"collection fee never exceeds the amount", plan(Rule{Provider: "*", Kind: "collection", Fixed: 5000}), "mpesa", "collection", 1000, 1000},
		{"payout fixed fee is added on top (not capped by amount)", plan(Rule{Provider: "*", Kind: "payout", Fixed: 5000}), "bank", "payout", 1000, 5000},
	}
	for _, c := range cases {
		if got := c.p.Quote(c.provider, c.kind, c.amount); got != c.want {
			t.Errorf("%s: fee = %d, want %d", c.name, got, c.want)
		}
	}
}

// Properties that must hold for ANY plan: a fee is never negative, a collection fee never
// exceeds its amount, and a higher amount never produces a lower fee when there is no cap.
func TestQuote_Properties(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 20000; i++ {
		rule := Rule{Provider: "*", Kind: "collection", Fixed: r.Int63n(5000), BPS: r.Int63n(1000), Min: r.Int63n(2000)}
		p := plan(rule)
		a := r.Int63n(1_000_000_000) + 1
		fee := p.Quote("x", "collection", a)
		if fee < 0 || fee > a {
			t.Fatalf("rule %+v amount %d => fee %d out of [0,amount]", rule, a, fee)
		}
		if bigger := p.Quote("x", "collection", a+r.Int63n(1000)); bigger < fee && fee < a {
			t.Fatalf("fee not monotonic: %d then %d (rule %+v)", fee, bigger, rule)
		}
	}
}

func TestValidate(t *testing.T) {
	ok := Plan{ID: "a", Name: "A", Rules: []Rule{{Provider: "*", Kind: "collection", BPS: 150}}}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid plan rejected: %v", err)
	}
	bad := map[string]Plan{
		"no id":            {Name: "x", Rules: ok.Rules},
		"no rules":         {ID: "a", Name: "A"},
		"unknown kind":     {ID: "a", Name: "A", Rules: []Rule{{Provider: "*", Kind: "bogus"}}},
		"negative bps":     {ID: "a", Name: "A", Rules: []Rule{{Provider: "*", Kind: "collection", BPS: -1}}},
		"bps over 100%":    {ID: "a", Name: "A", Rules: []Rule{{Provider: "*", Kind: "collection", BPS: 10001}}},
		"max below min":    {ID: "a", Name: "A", Rules: []Rule{{Provider: "*", Kind: "collection", Min: 100, Max: 50}}},
		"duplicate rule":   {ID: "a", Name: "A", Rules: []Rule{{Provider: "*", Kind: "collection"}, {Provider: "*", Kind: "collection"}}},
		"negative monthly": {ID: "a", Name: "A", MonthlyFee: -1, Rules: ok.Rules},
	}
	for name, p := range bad {
		if err := p.Validate(); err == nil {
			t.Errorf("%s: should be rejected", name)
		}
	}
}
