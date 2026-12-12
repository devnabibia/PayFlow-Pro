package payments

// The only legal moves. Everything that changes a payment's status goes through
// Service.transition, which enforces this table, so a late or duplicated provider
// callback can never move a payment backwards.
//
//	pending ──► processing ──► succeeded ──► reversed
//	   │             │
//	   └─────────────┴──────► failed
var transitions = map[Status][]Status{
	StatusPending:    {StatusProcessing, StatusFailed},
	StatusProcessing: {StatusSucceeded, StatusFailed},
	StatusSucceeded:  {StatusReversed},
	StatusFailed:     {},
	StatusReversed:   {},
}

// CanTransition reports whether from -> to is allowed.
func CanTransition(from, to Status) bool {
	for _, t := range transitions[from] {
		if t == to {
			return true
		}
	}
	return false
}

// IsTerminal reports whether no further provider-driven change is possible.
func IsTerminal(s Status) bool {
	return s == StatusFailed || s == StatusReversed || s == StatusSucceeded
}
