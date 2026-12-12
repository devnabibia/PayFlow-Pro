package monitoring

import "testing"

func TestMerge(t *testing.T) {
	d := Defaults()
	got, err := Merge(d, []byte(`{"velocity_dest": 3, "velocity_dest_action": "block"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.VelocityDest != 3 || got.VelocityDestAction != "block" {
		t.Errorf("overrides not applied: %+v", got)
	}
	if got.AmountOver != d.AmountOver || got.BurstPerMinute != d.BurstPerMinute {
		t.Errorf("unspecified fields must keep defaults: %+v", got)
	}
	for _, empty := range []string{"", "{}", "null"} {
		if g, err := Merge(d, []byte(empty)); err != nil || g != d {
			t.Errorf("%q should leave defaults untouched (err=%v)", empty, err)
		}
	}
	if _, err := Merge(d, []byte(`{"amount_over_action":"destroy"}`)); err == nil {
		t.Error("an unknown action must be rejected")
	}
	if _, err := Merge(d, []byte(`not json`)); err == nil {
		t.Error("malformed JSON must be rejected")
	}
}

func TestDefaultsAreFlagOnly(t *testing.T) {
	d := Defaults()
	for _, a := range []string{d.AmountOverAction, d.VelocityDestAction, d.NewDestAction} {
		if a != ActionFlag {
			t.Errorf("default action %q: blocking must be opt-in per merchant", a)
		}
	}
}
