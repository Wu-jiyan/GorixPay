package merchanttools

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	paymentmodel "gorixpay/internal/payment/model"
	paymentservice "gorixpay/internal/payment/service"

	"github.com/gin-gonic/gin"
)

// TestPayCodeLimiterCountsPerClientAndSlides pins the counter itself: the window
// belongs to one (merchant pid, client IP) pair, and once the oldest hits leave
// the window the client gets its allowance back.
func TestPayCodeLimiterCountsPerClientAndSlides(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	limiter := newPayCodeLimiter(2, time.Hour, func() time.Time { return now })

	if !limiter.allow(1001, "203.0.113.10") || !limiter.allow(1001, "203.0.113.10") {
		t.Fatal("the first two attempts must pass")
	}
	if limiter.allow(1001, "203.0.113.10") {
		t.Fatal("the third attempt must be refused")
	}
	// A refusal must not consume the window forever: the client keeps its state.
	if got := limiter.remaining(1001, "203.0.113.10"); got != 0 {
		t.Fatalf("remaining=%d, want 0", got)
	}

	// Another payer of the same merchant and the same payer of another merchant
	// each keep their own budget.
	if !limiter.allow(1001, "203.0.113.11") {
		t.Fatal("a different client IP must not inherit the quota")
	}
	if !limiter.allow(2002, "203.0.113.10") {
		t.Fatal("a different merchant pid must not inherit the quota")
	}

	// The window slides instead of resetting on a fixed boundary.
	now = now.Add(time.Hour + time.Second)
	if got := limiter.remaining(1001, "203.0.113.10"); got != 2 {
		t.Fatalf("remaining after the window slid=%d, want 2", got)
	}
	if !limiter.allow(1001, "203.0.113.10") {
		t.Fatal("the quota must come back once the window slid")
	}
}

// TestPayCodeLimiterPrunesExpiredKeys keeps a long running process from growing a
// map forever: keys whose hits are all outside the window are dropped.
func TestPayCodeLimiterPrunesExpiredKeys(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	limiter := newPayCodeLimiter(5, time.Hour, func() time.Time { return now })
	if !limiter.allow(1001, "203.0.113.20") {
		t.Fatal("first attempt refused")
	}
	if len(limiter.hits) != 1 {
		t.Fatalf("tracked keys=%d, want 1", len(limiter.hits))
	}
	now = now.Add(2 * time.Hour)
	// Any allow() prunes the whole map, not only the key being counted.
	if !limiter.allow(3003, "203.0.113.21") {
		t.Fatal("attempt refused")
	}
	if len(limiter.hits) != 1 {
		t.Fatalf("tracked keys=%d after pruning, want only the fresh one", len(limiter.hits))
	}
}

// TestPayCodePageAndSubmitShareOneQuota pins the binding on the anonymous routes:
// opening the form and submitting it both spend the same allowance, and the payer
// address of the created order is the real one, not the constant 127.0.0.1.
func TestPayCodePageAndSubmitShareOneQuota(t *testing.T) {
	_, db, starter := merchantToolsFixture(t, "merchanttools-http-quota")
	service := New(db, "https://pay.example", nil).WithPayments(paymentservice.New(db, nil), starter)
	// One attempt per hour makes the second call observable.
	service.limiter = newPayCodeLimiter(1, time.Hour, nil)
	handler := &Handler{service: service}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/pay/code/:payment_type", handler.payCodePage)
	router.POST("/pay/code/:payment_type", handler.payCodeSubmit)

	response := payCodeRequest(router, http.MethodGet, "/pay/code/alipay?pid=1001&amount=100", "", "203.0.113.30:5555")
	if response.Code != http.StatusOK {
		t.Fatalf("page: %d %s", response.Code, response.Body.String())
	}
	response = payCodeRequest(router, http.MethodGet, "/pay/code/alipay?pid=1001&amount=100", "", "203.0.113.30:5555")
	if response.Code != http.StatusTooManyRequests {
		t.Fatalf("second page view: %d %s, want 429", response.Code, response.Body.String())
	}

	form := url.Values{"pid": {"1001"}, "amount": {"100"}}.Encode()
	response = payCodeRequest(router, http.MethodPost, "/pay/code/alipay", form, "203.0.113.30:5556")
	if response.Code != http.StatusTooManyRequests {
		t.Fatalf("submit from the same address: %d %s, want 429", response.Code, response.Body.String())
	}
	if len(starter.calls) != 0 {
		t.Fatalf("a rate limited submit still created an order: %v", starter.calls)
	}

	// Another payer still gets through, and the order carries their address.
	response = payCodeRequest(router, http.MethodPost, "/pay/code/alipay", form, "198.51.100.30:5555")
	if response.Code != http.StatusFound {
		t.Fatalf("other payer: %d %s", response.Code, response.Body.String())
	}
	if len(starter.calls) != 1 {
		t.Fatalf("starter calls=%v", starter.calls)
	}
	var stored paymentmodel.Order
	if err := db.First(&stored, "trade_no = ?", starter.calls[0]).Error; err != nil {
		t.Fatal(err)
	}
	if stored.ClientIP == nil || *stored.ClientIP != "198.51.100.30" {
		t.Fatalf("order client_ip=%v, want the payer address", stored.ClientIP)
	}
}

func payCodeRequest(router http.Handler, method, path, body, remoteAddr string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	request.RemoteAddr = remoteAddr
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}
