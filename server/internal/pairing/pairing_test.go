package pairing

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestStoreSingleUseAndReplace(t *testing.T) {
	s := NewStore[int](time.Minute)
	first, _, err := s.Mint("u1", 1)
	if err != nil {
		t.Fatal(err)
	}
	second, _, _ := s.Mint("u1", 2)
	if _, _, ok := s.Redeem(first); ok {
		t.Error("replaced code redeemed")
	}
	uid, v, ok := s.Redeem(Group(second))
	if !ok || uid != "u1" || v != 2 {
		t.Errorf("redeem = %q %d %v, want u1 2 true", uid, v, ok)
	}
	if _, _, ok := s.Redeem(second); ok {
		t.Error("code redeemed twice")
	}
	third, _, _ := s.Mint("u1", 3)
	s.Now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if _, _, ok := s.Redeem(third); ok {
		t.Error("expired code redeemed")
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
