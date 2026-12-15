package service

import (
	"context"
	"testing"
	"time"

	financemodel "gorixpay/internal/finance/model"
	ledgermodel "gorixpay/internal/ledger/model"
	ledgerservice "gorixpay/internal/ledger/service"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func balanceFixture(t *testing.T) (*Service, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&financemodel.Refund{}, &ledgermodel.Account{}, &ledgermodel.Balance{},
		&ledgermodel.Transaction{}, &ledgermodel.Entry{}); err != nil {
		t.Fatal(err)
	}
	return New(db, ledgerservice.New(db, time.Now), time.Now), db
}

// seedMerchantBalance writes the account and balance a successful payment
// leaves behind, without going through the full ledger.
func seedMerchantBalance(t *testing.T, db *gorm.DB, merchantID string, available, frozen int64) ledgermodel.Account {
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
		AccountID: account.ID, Available: available, Frozen: frozen, Version: 1, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	return account
}

// seedPlatformCash funds the platform clearing account. A payment debits it and
// a refund credits it back, so it has to hold the money for the debit to balance.
func seedPlatformCash(t *testing.T, db *gorm.DB, available int64) ledgermodel.Account {
	t.Helper()
	now := time.Now().UTC()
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
	return account
}

// TestAvailableBalanceReportsTheAvailableBucket pins the read the admin refund
// guard relies on: the spendable amount, not the frozen one, and zero for a
// merchant the platform never credited.
func TestAvailableBalanceReportsTheAvailableBucket(t *testing.T) {
	service, db := balanceFixture(t)
	seedMerchantBalance(t, db, "merchant-1", 5000, 700)

	available, err := service.AvailableBalance(context.Background(), "merchant-1")
	if err != nil {
		t.Fatal(err)
	}
	if available != 5000 {
		t.Fatalf("available=%d, want 5000 (frozen money is not spendable)", available)
	}

	empty, err := service.AvailableBalance(context.Background(), "merchant-without-account")
	if err != nil {
		t.Fatal(err)
	}
	if empty != 0 {
		t.Fatalf("available=%d for a merchant without an account, want 0", empty)
	}

	if _, err := service.AvailableBalance(context.Background(), "  "); err == nil {
		t.Fatal("an empty merchant id must be an invalid request")
	}
}

// TestProcessRefundDebitsOnlyTheAvailableBucket keeps the guard honest: the
// amount AvailableBalance reports is exactly what an approved refund takes away.
func TestProcessRefundDebitsOnlyTheAvailableBucket(t *testing.T) {
	service, db := balanceFixture(t)
	seedMerchantBalance(t, db, "merchant-1", 5000, 700)
	// The platform clearing account holds the cash the payment debited into it;
	// the refund credits that asset account back, so it must be funded.
	seedPlatformCash(t, db, 100000)
	now := time.Now().UTC()
	refund := financemodel.Refund{
		ID: "refund-1", RefundNo: "RF1", MerchantID: "merchant-1", PaymentOrderID: "order-1",
		OutRefundNo: "OUT-RF1", Amount: 1000, Currency: "CNY", Reason: "退款",
		Status: financemodel.StatusPending, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&refund).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := service.ProcessRefund(context.Background(), ProcessRequest{
		ID: refund.ID, Action: "approve", ProcessedBy: "admin-1",
	}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	var balance ledgermodel.Balance
	if err := db.First(&balance, "account_id = ?", "account-merchant-1").Error; err != nil {
		t.Fatal(err)
	}
	if balance.Available != 4000 || balance.Frozen != 700 {
		t.Fatalf("balance=%d/%d, want 4000/700", balance.Available, balance.Frozen)
	}
	available, err := service.AvailableBalance(context.Background(), "merchant-1")
	if err != nil {
		t.Fatal(err)
	}
	if available != 4000 {
		t.Fatalf("available after refund=%d, want 4000", available)
	}
}
