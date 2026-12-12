package webhook

import (
	"strings"
	"testing"
	"time"
)

func TestSignVerify(t *testing.T) {
	body := []byte(`{"id":"evt_1"}`)
	now := time.Now()
	hdr := SignatureHeader("whsec_x", now.Unix(), body)

	if err := Verify("whsec_x", hdr, body, 5*time.Minute, now); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
	if err := Verify("whsec_other", hdr, body, 5*time.Minute, now); err == nil {
		t.Error("wrong secret accepted")
	}
	if err := Verify("whsec_x", hdr, []byte(`{"id":"evt_2"}`), 5*time.Minute, now); err == nil {
		t.Error("tampered body accepted")
	}
	if err := Verify("whsec_x", hdr, body, 5*time.Minute, now.Add(time.Hour)); err == nil {
		t.Error("stale timestamp (replay) accepted")
	}
	if err := Verify("whsec_x", "garbage", body, time.Minute, now); err == nil {
		t.Error("malformed header accepted")
	}
}

func TestBackoff(t *testing.T) {
	lo, hi := func() float64 { return 0 }, func() float64 { return 0.999999 }
	for attempt := 1; attempt <= 20; attempt++ {
		d0, d1 := Backoff(attempt, lo), Backoff(attempt, hi)
		if d0 > d1 {
			t.Fatalf("attempt %d: jitter range inverted", attempt)
		}
		if d1 > time.Hour {
			t.Fatalf("attempt %d: %s exceeds 1h cap", attempt, d1)
		}
	}
	if got := Backoff(1, hi); got < 2500*time.Millisecond || got > 5*time.Second {
		t.Errorf("attempt 1 = %s, want within [2.5s,5s]", got)
	}
	if Backoff(3, lo) < 10*time.Second { // 5s*2^2=20s, jitter floor 10s
		t.Error("backoff does not grow exponentially")
	}
	if Backoff(30, lo) != 30*time.Minute {
		t.Errorf("capped floor = %s, want 30m", Backoff(30, lo))
	}
}

func TestValidateTarget(t *testing.T) {
	bad := []string{"ftp://x.com", "not a url", "http://127.0.0.1/x", "http://10.0.0.5/x",
		"http://169.254.169.254/latest", "http://localhost:9000", "https://[::1]/"}
	for _, u := range bad {
		if err := ValidateTarget(u, false); err == nil {
			t.Errorf("%q should be rejected", u)
		}
	}
	for _, u := range []string{"https://merchant.example.com/hooks", "http://8.8.8.8/x"} {
		if err := ValidateTarget(u, false); err != nil {
			t.Errorf("%q rejected: %v", u, err)
		}
	}
	if err := ValidateTarget("http://127.0.0.1:9000", true); err != nil {
		t.Errorf("private allowed in dev mode, got %v", err)
	}
	if err := ValidateTarget("javascript:alert(1)", true); err == nil || !strings.HasPrefix(err.Error(), "url ") {
		t.Errorf("bad scheme must be rejected even in dev mode: %v", err)
	}
}
