package ledger

import (
	"errors"
	"testing"
)

func TestNormalize(t *testing.T) {
	cases := []struct {
		name    string
		p       Posting
		wantErr error
		wantLen int
	}{
		{"balanced", Posting{Reference: "r", Currency: "KES", Entries: []Entry{{"a", 100}, {"b", -100}}}, nil, 2},
		{"merges duplicates", Posting{Reference: "r", Currency: "KES", Entries: []Entry{{"a", 60}, {"a", 40}, {"b", -100}}}, nil, 2},
		{"drops zero lines", Posting{Reference: "r", Currency: "KES", Entries: []Entry{{"a", 100}, {"b", -100}, {"c", 0}}}, nil, 2},
		{"three way split", Posting{Reference: "r", Currency: "KES", Entries: []Entry{{"a", 100}, {"b", -97}, {"c", -3}}}, nil, 3},
		{"unbalanced", Posting{Reference: "r", Currency: "KES", Entries: []Entry{{"a", 100}, {"b", -99}}}, ErrUnbalanced, 0},
		{"single entry", Posting{Reference: "r", Currency: "KES", Entries: []Entry{{"a", 0}, {"b", 0}}}, ErrInvalid, 0},
		{"same account nets to zero", Posting{Reference: "r", Currency: "KES", Entries: []Entry{{"a", 100}, {"a", -100}}}, ErrInvalid, 0},
		{"no reference", Posting{Currency: "KES", Entries: []Entry{{"a", 1}, {"b", -1}}}, ErrInvalid, 0},
		{"no currency", Posting{Reference: "r", Entries: []Entry{{"a", 1}, {"b", -1}}}, ErrInvalid, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Normalize(c.p)
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("err=%v want %v", err, c.wantErr)
			}
			if err == nil && len(got) != c.wantLen {
				t.Fatalf("len=%d want %d", len(got), c.wantLen)
			}
		})
	}
}
