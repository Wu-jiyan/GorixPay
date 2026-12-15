package security

import (
	"context"
	"errors"
	"fmt"
	"testing"

	identityauth "gorixpay/internal/identity/auth"
)

// TestProxyAddressDoesNotSpendTheGlobalLoginBudget pins the availability guard:
// behind a reverse proxy every request reports 127.0.0.1, and an IP-keyed counter
// over that value would let a single spray lock every account out at once. The
// account dimension keeps working; the address dimension stands down.
func TestProxyAddressDoesNotSpendTheGlobalLoginBudget(t *testing.T) {
	fixture := newFixture(t, "security-login-proxy-address")
	ctx := context.Background()
	authService := newAuthService(fixture)
	proxyAddress := "127.0.0.1"
	for index := 0; index < maxClientIPFailures+10; index++ {
		identifier := fmt.Sprintf("proxied-%d", index)
		if _, err := authService.LoginAdministrator(ctx, identifier, "wrong-password", identityauth.LoginMetadata{IPAddress: proxyAddress}); !errors.Is(err, identityauth.ErrInvalidCredentials) {
			t.Fatalf("attempt %d err=%v", index, err)
		}
	}
	// The sprayed accounts are individually untouched, and the clean account still
	// logs in from the same proxy address.
	if _, err := authService.LoginAdministrator(ctx, testUsername, testPassword, identityauth.LoginMetadata{IPAddress: proxyAddress}); err != nil {
		t.Fatalf("proxy address should not lock the IP dimension: err=%v", err)
	}
}

// TestProxyAddressIsRecognised covers the values the guard must treat as "not a
// caller": loopback, IPv6 loopback, unspecified, empty, and malformed input.
func TestProxyAddressIsRecognised(t *testing.T) {
	for _, address := range []string{"127.0.0.1", "::1", "0.0.0.0", "::", ""} {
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
