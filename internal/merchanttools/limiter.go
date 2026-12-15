package merchanttools

import (
	"errors"
	"sync"
	"time"
)

// ErrPayCodeRateLimited means this client (merchant pid + IP) already used its
// hourly allowance of the anonymous pay code page.
var ErrPayCodeRateLimited = errors.New("pay code hourly quota exceeded")

// payCodeHourlyLimit is how often one client may open or submit the pay code page
// within payCodeWindow. The page needs no session: it creates a real order for a
// merchant found by pid, so without a quota one visitor could flood that merchant
// (and every channel behind them) with orders. Twenty per hour covers a payer who
// opens the form, mistypes the amount twice and retries.
const payCodeHourlyLimit = 20

// payCodeWindow is the sliding window of the quota.
const payCodeWindow = time.Hour

// payCodeKey identifies one client of one merchant's code. The pair matters: the
// same shopper scanning two merchants' codes must not spend one budget, and one
// merchant's payer must not be able to exhaust another merchant's.
type payCodeKey struct {
	pid int64
	ip  string
}

// payCodeLimiter is an in-process sliding window counter. Memory is the only
// requirement: a single instance deployment keeps the state, and a restart hands
// everybody a fresh quota, which is acceptable for an abuse brake on an anonymous
// page (the durable per-IP quota of the public test page stays in the database).
type payCodeLimiter struct {
	mu     sync.Mutex
	now    func() time.Time
	window time.Duration
	limit  int
	hits   map[payCodeKey][]time.Time
}

func newPayCodeLimiter(limit int, window time.Duration, now func() time.Time) *payCodeLimiter {
	if now == nil {
		now = time.Now
	}
	if window <= 0 {
		window = payCodeWindow
	}
	return &payCodeLimiter{
		now: now, window: window, limit: limit,
		hits: make(map[payCodeKey][]time.Time),
	}
}

// allow records one attempt and reports whether it fits in the window. Refused
// attempts are not recorded, so a client that keeps hammering the page does not
// extend its own lockout; it just stays at the limit until the window slides.
//
// A proxy address identifies the reverse proxy, not the payer: keying the quota
// on it would give one merchant's whole traffic a single 20/hour budget, which
// is an outage, not a brake. When the caller cannot be told apart we do not
// pretend to limit (the durable public test page keeps its own database quota).
func (limiter *payCodeLimiter) allow(pid int64, clientIP string) bool {
	if limiter == nil || limiter.limit <= 0 {
		return true
	}
	if isProxyAddress(clientIP) {
		return true
	}
	key := payCodeKey{pid: pid, ip: clientIP}
	now := limiter.now()
	cutoff := now.Add(-limiter.window)

	limiter.mu.Lock()
	defer limiter.mu.Unlock()

	limiter.prune(cutoff)
	recent := limiter.hits[key]
	if len(recent) >= limiter.limit {
		return false
	}
	limiter.hits[key] = append(recent, now)
	return true
}

// prune drops the timestamps that left the window and the keys that became empty,
// so a long running process cannot grow this map without bound. It runs under the
// caller's lock.
func (limiter *payCodeLimiter) prune(cutoff time.Time) {
	for key, stamps := range limiter.hits {
		kept := stamps[:0]
		for _, stamp := range stamps {
			if stamp.After(cutoff) {
				kept = append(kept, stamp)
			}
		}
		if len(kept) == 0 {
			delete(limiter.hits, key)
			continue
		}
		limiter.hits[key] = kept
	}
}

// count reports how many attempts the client still has in the window. Tests and
// diagnostics use it; the handlers only need allow.
func (limiter *payCodeLimiter) remaining(pid int64, clientIP string) int {
	if limiter == nil || limiter.limit <= 0 {
		return 0
	}
	cutoff := limiter.now().Add(-limiter.window)
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	remaining := limiter.limit
	for _, stamp := range limiter.hits[payCodeKey{pid: pid, ip: clientIP}] {
		if stamp.After(cutoff) {
			remaining--
		}
	}
	return remaining
}
