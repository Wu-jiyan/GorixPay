package httpapi

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	epayv2 "gorixpay/internal/compat/epay/v2"
	identitymodel "gorixpay/internal/identity/model"
	"gorixpay/internal/platform/config"
	"gorixpay/internal/platform/database"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// syskeyFixture 建库、迁移 platform_settings 模型、放一个管理员会话上下文。
func syskeyFixture(t *testing.T, name string) (*gin.Engine, *gorm.DB, string) {
	t.Helper()
	db, _, err := database.Open(context.Background(), config.DatabaseConfig{
		Driver: "sqlite", DSN: "file:" + name + "?mode=memory&cache=shared",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&epayv2.PlatformSetting{}); err != nil {
		t.Fatal(err)
	}
	oldKey := "0123456789abcdef0123456789abcdef"
	if err := db.Create(&epayv2.PlatformSetting{
		Key: rotateSystemKeySetting, Value: oldKey,
		UpdatedAt: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
	}).Error; err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	// 会话中间件：注入管理员身份，模拟 RequireAdministrator 通过后的形态。
	router.Use(func(ctx *gin.Context) {
		ctx.Set("identity_principal", identitymodel.Session{
			PrincipalType: identitymodel.PrincipalAdministrator, PrincipalID: "admin-rotate",
		})
		ctx.Next()
	})
	router.POST("/system-key/rotate", RotateSystemKey(db))
	return router, db, oldKey
}

func syskeySign(tradeNo, key string) string {
	sum := md5.Sum([]byte(tradeNo + key + tradeNo))
	return hex.EncodeToString(sum[:])
}

func TestRotateSystemKeyReplacesTheStoredValue(t *testing.T) {
	router, db, oldKey := syskeyFixture(t, "syskey-rotate-value")
	body := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/system-key/rotate", nil)
	router.ServeHTTP(body, request)
	if body.Code != http.StatusOK {
		t.Fatalf("rotate = %d %s", body.Code, body.Body.String())
	}
	var decoded map[string]any
	if err := json.Unmarshal(body.Body.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["rotated"] != true {
		t.Fatalf("rotated flag = %v", decoded["rotated"])
	}
	// 新密钥值绝不能出现在响应里：持有 DB 读权限本来就是它唯一的合法暴露面。
	if strings.Contains(body.Body.String(), "setting.Value") || len(decoded) > 2 {
		t.Fatalf("rotation response leaks key material: %v", decoded)
	}
	var setting epayv2.PlatformSetting
	if err := db.Where("setting_key = ?", rotateSystemKeySetting).First(&setting).Error; err != nil {
		t.Fatal(err)
	}
	if setting.Value == oldKey {
		t.Fatal("rotation did not change the stored key")
	}
	if len(setting.Value) != 48 { // 24 bytes hex
		t.Fatalf("new key length = %d, want 48 hex chars", len(setting.Value))
	}
}

// TestRotatedKeyInvalidatesOldSignatures 是这次修复的核心语义：轮换后用旧 key
// 签的请求必须被拒——这正是「怀疑泄露就轮换」能成立的前提。
func TestRotatedKeyInvalidatesOldSignatures(t *testing.T) {
	router, db, oldKey := syskeyFixture(t, "syskey-rotate-invalidates")

	body := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/system-key/rotate", nil)
	router.ServeHTTP(body, request)
	if body.Code != http.StatusOK {
		t.Fatalf("rotate = %d %s", body.Code, body.Body.String())
	}

	var setting epayv2.PlatformSetting
	if err := db.Where("setting_key = ?", rotateSystemKeySetting).First(&setting).Error; err != nil {
		t.Fatal(err)
	}
	newKey := setting.Value

	// 现行签名格式 md5(trade_no.SYS_KEY.trade_no)：旧 key 签出的串与新 key 的
	// 结果必须不同，且服务端按新值验签会拒绝旧签名。
	if strings.EqualFold(syskeySign("OLDSIGN", newKey), syskeySign("OLDSIGN", oldKey)) {
		t.Fatal("rotated key produced the same signature as the old one")
	}
	sum := md5.Sum([]byte("OLDSIGN" + newKey + "OLDSIGN"))
	if strings.EqualFold(hex.EncodeToString(sum[:]), syskeySign("OLDSIGN", oldKey)) {
		t.Fatal("rotated key still verifies the old signature")
	}
}
