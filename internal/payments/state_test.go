package payments

import "testing"

func TestStateMachine(t *testing.T) {
	all := []Status{StatusPending, StatusProcessing, StatusSucceeded, StatusFailed, StatusReversed}
	allowed := map[[2]Status]bool{
		{StatusPending, StatusProcessing}:   true,
		{StatusPending, StatusFailed}:       true,
		{StatusProcessing, StatusSucceeded}: true,
		{StatusProcessing, StatusFailed}:    true,
		{StatusSucceeded, StatusReversed}:   true,
	}
	for _, from := range all {
		for _, to := range all {
			if got, want := CanTransition(from, to), allowed[[2]Status{from, to}]; got != want {
				t.Errorf("CanTransition(%s,%s)=%v want %v", from, to, got, want)
			}
		}
	}
}

func TestNeverBackwards(t *testing.T) {
	// A terminal payment must not be able to re-enter an earlier state.
	for _, from := range []Status{StatusSucceeded, StatusFailed, StatusReversed} {
		for _, to := range []Status{StatusPending, StatusProcessing} {
			if CanTransition(from, to) {
				t.Errorf("%s -> %s must be impossible", from, to)
			}
		}
	}
	if CanTransition(StatusFailed, StatusSucceeded) {
		t.Error("failed -> succeeded must be impossible (late callbacks become discrepancies instead)")
	}
}
