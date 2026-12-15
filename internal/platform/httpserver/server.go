package httpserver

import (
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// NewRouter builds the HTTP engine. trustedProxies lists the addresses whose
// X-Forwarded-For header may be believed; pass nil to trust none.
//
// Gin trusts every proxy by default, which makes ClientIP() report whatever
// X-Forwarded-For the caller invented: the IP blacklist, the login lockout and
// the cashier rate limit would all key on a value the attacker controls. The
// previous hardcoded SetTrustedProxies(nil) was safe but equally useless — a
// deployment behind nginx saw 127.0.0.1 for every user, which turns any per-IP
// counter into a global one. The caller now supplies the list (config
// http.trusted_proxies) and the wiring layer defaults it to loopback, which is
// safe because the listener itself is loopback-only: anything that reaches the
// process already came from nginx or a local privileged process.
func NewRouter(logger *slog.Logger, mode string, trustedProxies []string) *gin.Engine {
	gin.SetMode(mode)
	router := gin.New()
	if err := router.SetTrustedProxies(trustedProxies); err != nil {
		logger.Warn("ignoring trusted proxy configuration", "error", err)
		_ = router.SetTrustedProxies(nil)
	}
	router.Use(requestID(), securityHeaders(), accessLog(logger), recovery(logger))
	router.NoRoute(func(ctx *gin.Context) {
		ctx.JSON(http.StatusNotFound, gin.H{"code": "not_found", "message": "resource not found"})
	})
	return router
}

func requestID() gin.HandlerFunc {
	return func(ctx *gin.Context) {
		id := ctx.GetHeader("X-Request-ID")
		if id == "" {
			id = uuid.NewString()
		}
		ctx.Set("request_id", id)
		ctx.Header("X-Request-ID", id)
		ctx.Next()
	}
}

func securityHeaders() gin.HandlerFunc {
	return func(ctx *gin.Context) {
		ctx.Header("X-Content-Type-Options", "nosniff")
		ctx.Header("X-Frame-Options", "DENY")
		ctx.Header("Referrer-Policy", "no-referrer")
		ctx.Next()
	}
}

func accessLog(logger *slog.Logger) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		started := time.Now()
		ctx.Next()
		logger.Info("http request",
			"request_id", ctx.GetString("request_id"),
			// 客户端 IP 是风控与溯源的第一手数据。TrustedProxies 已显式配置，
			// 这里的 ClientIP 不会把代理地址误当成来源。
			"client_ip", ctx.ClientIP(),
			"method", ctx.Request.Method,
			"path", ctx.Request.URL.Path,
			"status", ctx.Writer.Status(),
			"duration_ms", time.Since(started).Milliseconds(),
		)
	}
}

func recovery(logger *slog.Logger) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		defer func() {
			if value := recover(); value != nil {
				logger.Error("http panic", "request_id", ctx.GetString("request_id"), "panic", value, "stack", string(debug.Stack()))
				ctx.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"code": "internal_error", "message": "internal server error"})
			}
		}()
		ctx.Next()
	}
}
