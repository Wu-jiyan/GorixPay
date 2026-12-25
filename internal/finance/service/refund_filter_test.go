package service

import (
	"context"
	"testing"
	"time"

	financemodel "gorixpay/internal/finance/model"
	paymentmodel "gorixpay/internal/payment/model"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func refundFilterFixture(t *testing.T) (*Service, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&paymentmodel.Order{}, &financemodel.Refund{}); err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC) }
	return New(db, nil, now), db
}

func paidOrderForRefund(t *testing.T, db *gorm.DB, id, merchantID string, amount int64) paymentmodel.Order {
	t.Helper()
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	order := paymentmodel.Order{
		ID: id, TradeNo: "T-" + id, MerchantID: merchantID, OutTradeNo: "OUT-" + id,
		PaymentType: "alipay", Name: "退款过滤测试", Amount: amount, Currency: "CNY", Kind: paymentmodel.KindSale,
		Status: paymentmodel.StatusPaid, NotifyURL: "https://merchant.example/notify",
		PaidAt: &now, ExpiresAt: now.Add(time.Hour), CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&order).Error; err != nil {
		t.Fatal(err)
	}
	return order
}

// TestRefundsFilterByPaymentOrderID covers the per-order lookup the refund
// dialogs use to total previous partial refunds. Without it a page of the
// platform-wide refund list can push an older partial refund out of view and
// make the remaining refundable amount look larger than it is.
func TestRefundsFilterByPaymentOrderID(t *testing.T) {
	service, db := refundFilterFixture(t)
	first := paidOrderForRefund(t, db, "order-a", "merchant-a", 1000)
	second := paidOrderForRefund(t, db, "order-b", "merchant-a", 1000)
	ctx := context.Background()
	for _, request := range []CreateRefundRequest{
		{MerchantID: first.MerchantID, PaymentOrderID: first.ID, OutRefundNo: "OUT-REFUND-A", Amount: 300, Reason: "first partial"},
		{MerchantID: second.MerchantID, PaymentOrderID: second.ID, OutRefundNo: "OUT-REFUND-B", Amount: 100, Reason: "another order"},
	} {
		if _, _, err := service.CreateRefund(ctx, request); err != nil {
			t.Fatal(err)
		}
	}

	items, total, err := service.Refunds(ctx, Filter{MerchantID: first.MerchantID, PaymentOrderID: first.ID}, Page{Number: 1, Size: 20})
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(items) != 1 {
		t.Fatalf("total=%d len=%d, want only the refund of %s", total, len(items), first.ID)
	}
	if items[0].PaymentOrderID != first.ID || items[0].Amount != 300 {
		t.Fatalf("item=%+v", items[0])
	}

	other, total, err := service.Refunds(ctx, Filter{PaymentOrderID: second.ID}, Page{Number: 1, Size: 20})
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(other) != 1 || other[0].PaymentOrderID != second.ID {
		t.Fatalf("filtering by %s returned total=%d items=%+v", second.ID, total, other)
	}

	none, total, err := service.Refunds(ctx, Filter{PaymentOrderID: "order-without-refunds"}, Page{Number: 1, Size: 20})
	if err != nil {
		t.Fatal(err)
	}
	if total != 0 || len(none) != 0 {
		t.Fatalf("order without refunds returned total=%d items=%+v", total, none)
	}
}
