package service

import (
	"context"
	"regexp"
	"testing"
	"time"
)

// settingRow is the minimal system_settings mapping these tests need.
type settingRow struct {
	Key   string `gorm:"column:setting_key;primaryKey"`
	Value string `gorm:"column:setting_value"`
}

func (settingRow) TableName() string { return "system_settings" }

// TestTradeNoShapeFollowsTheSetting pins both shapes and the invariant they
// share: the 14-digit timestamp prefix. The huifu plugin derives YYYYMMDD from
// trade_no[:8], and operators reconcile by date, so the prefix must survive any
// format change.
func TestTradeNoShapeFollowsTheSetting(t *testing.T) {
	db := testDatabase(t, "service-tradeno-shape")
	if err := db.AutoMigrate(&settingRow{}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
	service := New(db, func() time.Time { return now })

	legacyPattern := regexp.MustCompile(`^20261215110000\d{5}$`)
	strongPattern := regexp.MustCompile(`^20261215110000\d{13}$`)

	legacy, err := service.generateTradeNo(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if !legacyPattern.MatchString(legacy) {
		t.Fatalf("default shape = %q, want 19 digits with the timestamp prefix", legacy)
	}

	if err := db.Create(&settingRow{Key: settingTradeNoFormat, Value: "strong"}).Error; err != nil {
		t.Fatal(err)
	}
	first, err := service.generateTradeNo(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.generateTradeNo(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if !strongPattern.MatchString(first) || !strongPattern.MatchString(second) {
		t.Fatalf("strong shape = %q / %q, want 27 digits with the timestamp prefix", first, second)
	}
	if first == second {
		t.Fatal("strong shape repeated the same number twice in one second")
	}
	// The date prefix is what huifu's orgDate reads.
	if first[:8] != "20261215" {
		t.Fatalf("strong prefix = %q, want 20261215", first[:8])
	}
}

// TestTradeNoShapeRejectsUnknownValues keeps a typo from silently narrowing the
// number space: anything but "strong" stays on the upstream-compatible legacy
// shape.
func TestTradeNoShapeRejectsUnknownValues(t *testing.T) {
	db := testDatabase(t, "service-tradeno-unknown")
	if err := db.AutoMigrate(&settingRow{}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
	service := New(db, func() time.Time { return now })
	for _, value := range []string{"STRONGER", "random", "", " ", "strong-ish"} {
		if err := db.Where("setting_key = ?", settingTradeNoFormat).Delete(&settingRow{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&settingRow{Key: settingTradeNoFormat, Value: value}).Error; err != nil {
			t.Fatal(err)
		}
		bound, width := service.tradeNoShape(ctx)
		if bound != 100000 || width != 5 {
			t.Fatalf("value %q produced bound=%d width=%d, want legacy", value, bound, width)
		}
	}
}
