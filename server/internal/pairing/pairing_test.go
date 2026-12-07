package pairing

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestStoreSingleUseManyLiveAndPerCodeTTL(t *testing.T) {
	s := NewStore[int]()
	short, _, err := s.Mint("u1", 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	long, _, _ := s.Mint("u1", 2, time.Hour)
	other, _, _ := s.Mint("u1", 3, time.Hour)

	// Both earlier codes stay live: minting does not replace them.
	uid, v, ok := s.Redeem(Group(other))
	if !ok || uid != "u1" || v != 3 {
		t.Errorf("redeem = %q %d %v, want u1 3 true", uid, v, ok)
	}
	if _, _, ok := s.Redeem(other); ok {
		t.Error("code redeemed twice")
	}

	// Each code keeps its own life.
	s.Now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if _, _, ok := s.Redeem(short); ok {
		t.Error("expired code redeemed")
	}
	if _, v, ok := s.Redeem(long); !ok || v != 2 {
		t.Errorf("long-lived code redeem = %d %v, want 2 true", v, ok)
	}
}

func TestNormalize(t *testing.T) {
	if got := Normalize(" abc-def ghj "); got != "ABCDEFGHJ" {
		t.Errorf("Normalize = %q", got)
	}
}

func TestLimiterAndClientIP(t *testing.T) {
	l := NewLimiter(2, time.Minute)
	if !l.Allow("a") || !l.Allow("a") || l.Allow("a") {
		t.Error("limiter did not cut off the third attempt")
	}
	if !l.Allow("b") {
		t.Error("limiter shared budget across keys")
	}
	if l.RetryIn("a") <= 0 || l.RetryIn("b") != 0 {
		t.Error("RetryIn wrong")
	}
	req := httptest.NewRequest("POST", "/", nil)
	req.RemoteAddr = "192.0.2.1:1234"
	if got := ClientIP(req); got != "192.0.2.1" {
		t.Errorf("ClientIP = %q", got)
	}
	req.Header.Set("X-Forwarded-For", "198.51.100.1, 203.0.113.7")
	if got := ClientIP(req); got != "203.0.113.7" {
		t.Errorf("ClientIP behind proxy = %q", got)
	}
}
