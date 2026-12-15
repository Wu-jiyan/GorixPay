package httpapi

import (
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"time"

	epayv2 "gorixpay/internal/compat/epay/v2"
	identitymodel "gorixpay/internal/identity/model"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// rotateSystemKeySetting is the platform-wide V1 internal key
// (Epay $conf['syskey'] 的对应物). Rotation keeps the signature format
// md5(trade_no.SYS_KEY.trade_no) untouched — the key only ever lives server-side,
// so rotating invalidates every previously signed request without any protocol
// change: callers hold no key material, they authenticate with it per request
// against the current value.
const rotateSystemKeySetting = "epay.v1.system_key"

// RotateSystemKey replaces the platform internal V1 key. The new value is never
// returned over HTTP: the key only lives in system_settings, and anyone who
// needs it demonstrably already has database read access (the documented trust
// boundary for the internal modes). Rotation exists so a suspected leak can be
// invalidated without touching code.
func RotateSystemKey(db *gorm.DB) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		if db == nil {
			ctx.JSON(http.StatusServiceUnavailable, gin.H{"code": "storage_unavailable", "message": "数据库不可用"})
			return
		}
		buffer := make([]byte, 24)
		if _, err := rand.Read(buffer); err != nil {
			ctx.JSON(http.StatusInternalServerError, gin.H{"code": "rotate_failed", "message": "生成新密钥失败"})
			return
		}
		now := time.Now().UTC()
		record := epayv2.PlatformSetting{Key: rotateSystemKeySetting, Value: hex.EncodeToString(buffer), UpdatedAt: now}
		if err := db.WithContext(ctx.Request.Context()).
			Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "setting_key"}},
				DoUpdates: clause.Assignments(map[string]any{"setting_value": record.Value, "updated_at": now}),
			}).
			Create(&record).Error; err != nil {
			ctx.JSON(http.StatusInternalServerError, gin.H{"code": "rotate_failed", "message": "写入新密钥失败"})
			return
		}
		// 审计：轮换是敏感动作。actor 由同组的 audit 中间件落 audit_events，
		// 这里再打一条带 actor 的运行日志，方便和 usage 日志（每次 syskey
		// 使用都有 Warn）对出「泄露 → 轮换」的完整时间线。
		actor := ""
		if raw, ok := ctx.Get("identity_principal"); ok {
			if session, ok := raw.(identitymodel.Session); ok {
				actor = session.PrincipalID
			}
		}
		slog.Warn("platform syskey rotated", "actor", actor, "client_ip", ctx.ClientIP())
		ctx.JSON(http.StatusOK, gin.H{"rotated": true, "rotated_at": now.Format(time.RFC3339)})
	}
}
