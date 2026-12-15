package merchanttools

import (
	"testing"
	"time"
)

// TestProxyAddressSkipsThePayCodeQuota pins the availability guard: with a
// reverse proxy that does not forward the client address, every payer looks like
// 127.0.0.1 and a 20/hour budget would be shared by all of them.
func TestProxyAddressSkipsThePayCodeQuota(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	limiter := newPayCodeLimiter(2, time.Hour, func() time.Time { return now })

	for attempt := 0; attempt < 10; attempt++ {
		if !limiter.allow(1001, "127.0.0.1") {
			t.Fatalf("proxy address refused at attempt %d", attempt)
		}
	}
	// A real caller address is still bounded.
	if !limiter.allow(1001, "203.0.113.7") {
		t.Fatal("real address refused its first attempt")
	}
	if !limiter.allow(1001, "203.0.113.7") {
		t.Fatal("real address refused its second attempt")
	}
	if limiter.allow(1001, "203.0.113.7") {
		t.Fatal("real address exceeded the quota without being refused")
	}
}

func TestProxyAddressDetection(t *testing.T) {
	for _, address := range []string{"127.0.0.1", "::1", "0.0.0.0", "::", "", "  "} {
		if !isProxyAddress(address) {
			t.Fatalf("%q should be treated as a proxy address", address)
		}
	}
	for _, address := range []string{"203.0.113.7", "2001:db8::5", "not-an-ip"} {
		if isProxyAddress(address) {
			t.Fatalf("%q should be treated as a caller address", address)
		}
	}
}
