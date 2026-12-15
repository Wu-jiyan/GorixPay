package merchanttools

import (
	"net"
	"strings"
)

// isProxyAddress reports whether the address identifies the reverse proxy rather
// than the caller (loopback, unspecified, or empty). Per-IP brakes must skip such
// values: collapsing every visitor into one bucket turns a brake into an outage.
func isProxyAddress(address string) bool {
	trimmed := strings.TrimSpace(address)
	if trimmed == "" {
		return true
	}
	parsed := net.ParseIP(trimmed)
	if parsed == nil {
		return false
	}
	return parsed.IsLoopback() || parsed.IsUnspecified()
}
