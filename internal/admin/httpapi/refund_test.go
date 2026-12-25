package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	financemodel "gorixpay/internal/finance/model"
	financeservice "gorixpay/internal/finance/service"
	identitymodel "gorixpay/internal/identity/model"
	ledgermodel "gorixpay/internal/ledger/model"
	ledgerservice "gorixpay/internal/ledger/service"
	paymentmodel "gorixpay/internal/payment/model"
	"gorixpay/internal/platform/config"
	"gorixpay/internal/platform/database"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// stubRefundReconciler records the channel refunds it was asked to execute. The
// whole point of the balance pre-check is that this must stay silent when the
// merchant cannot cover the refund: money would leave the channel first.
type stubRefundReconciler struct {
	calls []refundCall
}

type refundCall struct {
	RefundNo string
	Amount   int64
}

func (reconciler *stubRefundReconciler) Refund(_ context.Context, _ paymentmodel.Order, refundNo string, amount int64, _ string) (string, error) {
	reconciler.calls = append(reconciler.calls, refundCall{RefundNo: refundNo, Amount: amount})
	return "CHANNEL-REFUND-1", nil
}

// refundRouter mounts the admin refund endpoint with a stubbed session and a real
// finance service, so the handler runs the same code path production does.
func refundRouter(t *testing.T, name string) (http.Handler, *gorm.DB, *stubRefundReconciler) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, _, err := database.Open(context.Background(), config.DatabaseConfig{
		Driver: "sqlite", DSN: "file:" + name + "?mode=memory&cache=shared",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&paymentmodel.Order{}, &financemodel.Refund{}, &ledgermodel.Account{},
		&ledgermodel.Balance{}, &ledgermodel.Transaction{}, &ledgermodel.Entry{}); err != nil {
		t.Fatal(err)
	}
	ledger := ledgerservice.New(db, time.Now)
	reconciler := &stubRefundReconciler{}
	handler := &Handler{db: db, finance: financeservice.New(db, ledger, time.Now)}
	WithRefundReconciler(reconciler)(handler)
	router := gin.New()
	router.POST("/api/v1/admin/orders/:id/refund",
		stubAdminSession("admin-1"), handler.refundOrder)
	return router, db, reconciler
}

// stubAdminSession sets the same context value identityhttp.Authenticate does, so
// MustSession resolves the operator without a database session round trip.
func stubAdminSession(principalID string) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		ctx.Set("identity_principal", identitymodel.Session{
			PrincipalType: identitymodel.PrincipalAdministrator, PrincipalID: principalID,
		})
		ctx.Next()
	}
}

func paidRefundOrder(t *testing.T, db *gorm.DB, merchantID string, amount int64) paymentmodel.Order {
	t.Helper()
	now := time.Now().UTC()
	order := paymentmodel.Order{
		ID: "order-" + merchantID, TradeNo: "T-" + merchantID, MerchantID: merchantID, OutTradeNo: "OUT-" + merchantID,
		PaymentType: "alipay", Name: "退款测试", Amount: amount, Currency: "CNY", Kind: paymentmodel.KindSale,
		Status: paymentmodel.StatusPaid, NotifyURL: "https://merchant.example/notify",
		PaidAt: &now, ExpiresAt: now.Add(time.Minute), CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&order).Error; err != nil {
		t.Fatal(err)
	}
	return order
}

// creditMerchant seeds the ledger credit a completed payment would have made.
func creditMerchant(t *testing.T, db *gorm.DB, merchantID string, available int64) {
	t.Helper()
	now := time.Now().UTC()
	account := ledgermodel.Account{
		ID: "account-" + merchantID, OwnerType: "merchant", OwnerID: merchantID, Purpose: "balance",
		Category: ledgermodel.CategoryLiability, Currency: "CNY", Status: ledgermodel.AccountActive,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&ledgermodel.Balance{
		AccountID: account.ID, Available: available, Version: 1, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
}

// creditPlatform seeds the platform clearing account a refund credits back.
func creditPlatform(t *testing.T, db *gorm.DB, available int64) {
	t.Helper()
	now := time.Now().UTC()
	var existing ledgermodel.Account
	err := db.First(&existing, "owner_type = ? AND owner_id = ? AND purpose = ?", "platform", "platform", "cash").Error
	if err == nil {
		return
	}
	account := ledgermodel.Account{
		ID: "account-platform-cash", OwnerType: "platform", OwnerID: "platform", Purpose: "cash",
		Category: ledgermodel.CategoryAsset, Currency: "CNY", Status: ledgermodel.AccountActive,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&ledgermodel.Balance{
		AccountID: account.ID, Available: available, Version: 1, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
}

func performRefund(t *testing.T, router http.Handler, orderID, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/api/v1/admin/orders/"+orderID+"/refund", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

// TestRefundRefusesWhenTheMerchantCannotCoverIt pins the ordering that leaked
// money: the channel refund ran first and the ledger debit came second, so a
// merchant with an empty balance still had their buyer refunded while the refund
// record stayed pending forever. Now the balance is checked before the channel is
// touched, and nothing leaves the channel.
func TestRefundRefusesWhenTheMerchantCannotCoverIt(t *testing.T) {
	router, db, reconciler := refundRouter(t, "admin-refund-insufficient")
	order := paidRefundOrder(t, db, "merchant-broke", 1000)
	// The merchant holds less than the refund, which is enough to trip the guard:
	// the check must compare against the refund amount, not just look for money.
	creditMerchant(t, db, "merchant-broke", 100)

	response := performRefund(t, router, order.ID, `{"execute":true}`)
	if response.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var body struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Code != "insufficient_balance" || !strings.Contains(body.Message, "商户可用余额不足") {
		t.Fatalf("body=%+v", body)
	}
	if len(reconciler.calls) != 0 {
		t.Fatalf("channel refund was executed anyway: %+v", reconciler.calls)
	}
	// The refusal happens before any money moves and before a refund record is
	// filed, so a retry cannot pile up pending records that eat the order's
	// refundable amount.
	var transactions int64
	if err := db.Model(&ledgermodel.Transaction{}).Count(&transactions).Error; err != nil {
		t.Fatal(err)
	}
	if transactions != 0 {
		t.Fatalf("ledger transactions=%d, want none", transactions)
	}
	var refunds int64
	if err := db.Model(&financemodel.Refund{}).Where("payment_order_id = ?", order.ID).Count(&refunds).Error; err != nil {
		t.Fatal(err)
	}
	if refunds != 0 {
		t.Fatalf("refunds=%d, want none filed", refunds)
	}
}

// TestRefundExecutesWhenTheBalanceCoversIt keeps the happy path working: enough
// available balance means the channel refund runs and the ledger debit lands.
func TestRefundExecutesWhenTheBalanceCoversIt(t *testing.T) {
	router, db, reconciler := refundRouter(t, "admin-refund-covered")
	order := paidRefundOrder(t, db, "merchant-funded", 1000)
	creditMerchant(t, db, "merchant-funded", 5000)
	creditPlatform(t, db, 100000)

	response := performRefund(t, router, order.ID, `{"execute":true,"amount":1000}`)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if len(reconciler.calls) != 1 || reconciler.calls[0].Amount != 1000 {
		t.Fatalf("channel refunds=%+v", reconciler.calls)
	}
	var body struct {
		Channel       string              `json:"channel"`
		ChannelRefund string              `json:"channel_refund_no"`
		Refund        financemodel.Refund `json:"refund"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Channel != "refunded" || body.ChannelRefund != "CHANNEL-REFUND-1" {
		t.Fatalf("body=%+v", body)
	}
	if body.Refund.Status != financemodel.StatusApproved {
		t.Fatalf("refund status=%s, want approved", body.Refund.Status)
	}
	var balance ledgermodel.Balance
	if err := db.First(&balance, "account_id = ?", "account-merchant-funded").Error; err != nil {
		t.Fatal(err)
	}
	if balance.Available != 4000 {
		t.Fatalf("available balance=%d, want 4000", balance.Available)
	}
}

// TestPartialRefundsExecuteUpToTheCumulativeLimit covers partial refunds through
// the same order-refund endpoint operators use. Each request sends only its own
// amount to the channel and debits only that amount, the order stays refundable
// for the rest, and once the slices add up to the order total no further refund
// is accepted. The over-limit call must stop before touching the channel.
func TestPartialRefundsExecuteUpToTheCumulativeLimit(t *testing.T) {
	router, db, reconciler := refundRouter(t, "admin-refund-partial-cumulative")
	order := paidRefundOrder(t, db, "merchant-partial", 1000)
	creditMerchant(t, db, "merchant-partial", 5000)
	creditPlatform(t, db, 100000)

	for _, step := range []struct {
		name       string
		amount     string
		wantStatus int
		wantAmount int64
	}{
		{name: "first slice", amount: "300", wantStatus: http.StatusOK, wantAmount: 300},
		{name: "second slice", amount: "500", wantStatus: http.StatusOK, wantAmount: 500},
		// The merchant still has enough available balance for this one, so it is
		// the finance layer's remaining-refundable check that has to refuse it.
		{name: "past remaining", amount: "201", wantStatus: http.StatusConflict},
		{name: "last slice", amount: "200", wantStatus: http.StatusOK, wantAmount: 200},
	} {
		t.Run(step.name, func(t *testing.T) {
			response := performRefund(t, router, order.ID, `{"execute":true,"amount":`+step.amount+`}`)
			if response.Code != step.wantStatus {
				t.Fatalf("status=%d want %d body=%s", response.Code, step.wantStatus, response.Body.String())
			}
			if step.wantStatus != http.StatusOK {
				var body struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				}
				if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if body.Code != "finance_conflict" || !strings.Contains(body.Message, "refund amount exceeds payment amount") {
					t.Fatalf("body=%+v", body)
				}
				return
			}
			var body struct {
				Channel string              `json:"channel"`
				Refund  financemodel.Refund `json:"refund"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Channel != "refunded" || body.Refund.Status != financemodel.StatusApproved || body.Refund.Amount != step.wantAmount {
				t.Fatalf("body=%+v", body)
			}
		})
	}

	if len(reconciler.calls) != 3 {
		t.Fatalf("channel refund calls=%+v, want only the three accepted slices", reconciler.calls)
	}
	for index, want := range []int64{300, 500, 200} {
		if reconciler.calls[index].Amount != want {
			t.Errorf("call %d amount=%d want %d", index, reconciler.calls[index].Amount, want)
		}
	}
	var balance ledgermodel.Balance
	if err := db.First(&balance, "account_id = ?", "account-merchant-partial").Error; err != nil {
		t.Fatal(err)
	}
	if balance.Available != 4000 {
		t.Fatalf("available balance=%d, want 5000-300-500-200=4000", balance.Available)
	}
	var refunds []financemodel.Refund
	if err := db.Where("payment_order_id = ?", order.ID).Find(&refunds).Error; err != nil {
		t.Fatal(err)
	}
	if len(refunds) != 3 {
		t.Fatalf("stored refunds=%d, want 3 (the refused slice must not file one)", len(refunds))
	}
	var total int64
	for _, refund := range refunds {
		if refund.Status != financemodel.StatusApproved {
			t.Errorf("refund %s status=%s want approved", refund.RefundNo, refund.Status)
		}
		total += refund.Amount
	}
	if total != order.Amount {
		t.Fatalf("refunded total=%d want %d", total, order.Amount)
	}
	var refreshed paymentmodel.Order
	if err := db.First(&refreshed, "id = ?", order.ID).Error; err != nil {
		t.Fatal(err)
	}
	if refreshed.Status != paymentmodel.StatusPaid {
		t.Fatalf("order status=%s, part-refunded orders must stay readable as paid", refreshed.Status)
	}
}

// TestRefundWithoutExecuteNeverTouchesTheChannel keeps the filing flow separate:
// a refund filed for approval must not be blocked by the balance check, because
// nothing moves until somebody approves it.
func TestRefundWithoutExecuteNeverTouchesTheChannel(t *testing.T) {
	router, db, reconciler := refundRouter(t, "admin-refund-file-only")
	order := paidRefundOrder(t, db, "merchant-unfunded", 1000)

	response := performRefund(t, router, order.ID, `{}`)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if len(reconciler.calls) != 0 {
		t.Fatalf("channel refund ran for a filed-only request: %+v", reconciler.calls)
	}
	var refund financemodel.Refund
	if err := db.Where("payment_order_id = ?", order.ID).First(&refund).Error; err != nil {
		t.Fatal(err)
	}
	if refund.Status != financemodel.StatusPending {
		t.Fatalf("refund status=%s", refund.Status)
	}
}
