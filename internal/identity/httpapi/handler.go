package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"gorixpay/internal/identity/auth"
	"gorixpay/internal/identity/model"
	"gorixpay/internal/identity/session"
	"gorixpay/internal/settings"

	"github.com/gin-gonic/gin"
	"github.com/go-playground/validator/v10"
	"gorm.io/gorm"
)

const (
	sessionCookieName = "gorixpay_session"
	principalKey      = "identity_principal"
	// registerPasswordField is the JSON field name the validation error uses for
	// the signup password.
	registerPasswordField = "Password"
)

type Handler struct {
	auth     *auth.Service
	sessions *session.Service
	// database lets the session middleware re-check a merchant's status on every
	// authenticated request. It is optional so embeddings and tests that only
	// exercise the session check keep working.
	database *gorm.DB
	// exposeSessionTokens mirrors the session token into JSON bodies. Off by
	// default: the browsing client gets an HttpOnly cookie, and a token in the
	// body is readable by any script on the page. Non-production deployments that
	// drive the API with bearer tokens switch it on explicitly.
	exposeSessionTokens bool
	// secureCookies forces the Secure flag. A reverse proxy terminates TLS and
	// forwards plain HTTP, so ctx.Request.TLS is nil on the only hop this process
	// sees; without the flag the session cookie would travel over cleartext.
	secureCookies bool
	// settings reads the registration gate (register.mode). Nil means "always
	// open", which keeps tests and embeddings of the service working.
	settings *settings.Reader
	// verifier checks the signup verification code; verifyChannel answers which
	// channel the console requires ("off" disables the check).
	verifier      CodeVerifier
	verifyChannel func(context.Context) string
}

// Options for the registration gate, matching 上游 Epay 的 reg_open.
const (
	registrationOpen    = "open"
	registrationClosed  = "closed"
	registrationInvite  = "invite"
	settingRegisterMode = "register.mode"
	defaultRegisterMode = registrationOpen
)

// WithSettings wires the setting reader used by the registration gate.
func WithSettings(reader *settings.Reader) Option {
	return func(handler *Handler) {
		handler.settings = reader
	}
}

// CodeVerifier checks a delivered verification code against a scene+target pair.
// internal/notify implements it; the identity package only needs the contract.
type CodeVerifier interface {
	VerifyCode(ctx context.Context, scene, target, code string) error
}

// WithCodeVerifier wires signup verification (register.verify_channel). The
// channel callback answers "off", "email" or "phone" so the gate follows the
// console setting on every request.
func WithCodeVerifier(verifier CodeVerifier, channel func(context.Context) string) Option {
	return func(handler *Handler) {
		handler.verifier = verifier
		handler.verifyChannel = channel
	}
}

// requiredVerifyChannel answers "" when signup verification is off, otherwise
// "email" or "phone".
func (handler *Handler) requiredVerifyChannel(ctx context.Context) string {
	if handler.verifier == nil || handler.verifyChannel == nil {
		return ""
	}
	switch channel := strings.ToLower(strings.TrimSpace(handler.verifyChannel(ctx))); channel {
	case "email", "phone":
		return channel
	default:
		return ""
	}
}

// registrationMode answers the configured gate, defaulting to open when nothing
// is configured (and when the reader is absent).
func (handler *Handler) registrationMode(ctx context.Context) string {
	if handler.settings == nil {
		return registrationOpen
	}
	switch mode := strings.ToLower(handler.settings.TextOr(ctx, settingRegisterMode, defaultRegisterMode)); mode {
	case registrationOpen, registrationClosed, registrationInvite:
		return mode
	default:
		return registrationOpen
	}
}

// Option tweaks what Register builds.
type Option func(*Handler)

// WithSecureCookies marks the session cookie Secure regardless of the inbound
// hop. The wiring layer enables it when the public URL is https.
func WithSecureCookies(enabled bool) Option {
	return func(handler *Handler) { handler.secureCookies = enabled }
}

// WithDatabase wires the handle used to re-check a principal's status on every
// authenticated request. Without it Register falls back to the auth service's
// own handle.
func WithDatabase(db *gorm.DB) Option {
	return func(handler *Handler) { handler.database = db }
}

// WithSessionTokensInBody mirrors the session token into the login bodies. The
// wiring layer enables it outside production so bearer-token clients keep
// working; the default stays cookie-only.
func WithSessionTokensInBody(enabled bool) Option {
	return func(handler *Handler) { handler.exposeSessionTokens = enabled }
}

func (handler *Handler) secureCookie(ctx *gin.Context) bool {
	return handler.secureCookies || ctx.Request.TLS != nil
}

// sessionPayload adds the session token to a login body only when the wiring
// layer switched it on. The cookie is written either way, so the browser flow is
// unchanged while a default deployment never repeats the token in JSON.
func (handler *Handler) sessionPayload(payload gin.H, token string) gin.H {
	if handler.exposeSessionTokens {
		payload["token"] = token
	}
	return payload
}

// WriteSessionCookie sets the session cookie exactly like a password login does.
// Other login paths (OAuth callback, QR login) call it so a browser ends up with
// the HttpOnly cookie the SPA relies on instead of a token in JavaScript.
func WriteSessionCookie(ctx *gin.Context, token string, expires time.Time, secure bool) {
	http.SetCookie(ctx.Writer, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		Expires:  expires,
		HttpOnly: true,
		Secure:   secure || ctx.Request.TLS != nil,
		SameSite: http.SameSiteLaxMode,
	})
}

func Register(group *gin.RouterGroup, authService *auth.Service, sessions *session.Service, options ...Option) {
	handler := &Handler{auth: authService, sessions: sessions}
	for _, option := range options {
		option(handler)
	}
	if handler.database == nil && authService != nil {
		handler.database = authService.Database()
	}
	group.POST("/auth/merchant/login", handler.loginMerchant)
	group.POST("/auth/administrator/login", handler.loginAdministrator)
	group.POST("/auth/register", handler.registerMerchant)
	protected := group.Group("/auth", Authenticate(sessions, handler.database))
	protected.GET("/me", handler.me)
	protected.POST("/logout", handler.logout)
}

func RequireAdministrator() gin.HandlerFunc {
	return func(ctx *gin.Context) {
		identity := MustSession(ctx)
		if identity.PrincipalType != model.PrincipalAdministrator {
			ctx.AbortWithStatusJSON(http.StatusForbidden, gin.H{"code": "forbidden", "message": "administrator access required"})
			return
		}
		ctx.Next()
	}
}

type loginRequest struct {
	Identifier string `json:"identifier" binding:"required"`
	Password   string `json:"password" binding:"required"`
	// Optional anti-bot and second-factor fields. The security package decides
	// whether they are required.
	CaptchaID   string `json:"captcha_id"`
	CaptchaCode string `json:"captcha_code"`
	TOTPCode    string `json:"totp_code"`
}

type registerMerchantRequest struct {
	Identifier string `json:"identifier" binding:"required"`
	// Four characters was short enough to guess inside the lockout window, so the
	// edge now matches the platform password policy (8-72 runes).
	Password string `json:"password" binding:"required,min=8,max=72"`
	Invite   string `json:"invite"`
	// InviteCode is a registration invite code issued by the operator, separate
	// from the inviter code above.
	InviteCode string `json:"invite_code"`
	// VerifyCode is the email/phone code sent for the register scene, required
	// when the operator turned on 注册验证（register.verify_channel）.
	VerifyCode string `json:"verify_code"`
}

func (handler *Handler) registerMerchant(ctx *gin.Context) {
	var request registerMerchantRequest
	if err := ctx.ShouldBindJSON(&request); err != nil {
		writeRegisterRequestError(ctx, err)
		return
	}
	// 注册门禁：上游 Epay 的「开放注册」是 开启 / 关闭 / 仅邀请 三态（admin/set.php
	// 的 reg_open），关掉或只允许邀请时这里必须拦住，否则注册通道永远敞着。
	if mode := handler.registrationMode(ctx); mode != registrationOpen {
		if mode == registrationClosed {
			ctx.JSON(http.StatusForbidden, gin.H{"code": "register_closed", "message": "站点暂未开放注册"})
			return
		}
		if strings.TrimSpace(request.Invite) == "" && strings.TrimSpace(request.InviteCode) == "" {
			ctx.JSON(http.StatusForbidden, gin.H{"code": "invite_required", "message": "本站仅限邀请注册，请填写邀请码"})
			return
		}
	}
	// 注册验证（register.verify_channel）：要求邮箱或手机收到的验证码。
	if channel := handler.requiredVerifyChannel(ctx); channel != "" {
		identifier := strings.TrimSpace(request.Identifier)
		if channel == "email" && !strings.Contains(identifier, "@") {
			ctx.JSON(http.StatusBadRequest, gin.H{"code": "verify_channel_mismatch", "message": "本站要求使用邮箱注册"})
			return
		}
		if channel == "phone" && strings.Contains(identifier, "@") {
			ctx.JSON(http.StatusBadRequest, gin.H{"code": "verify_channel_mismatch", "message": "本站要求使用手机号注册"})
			return
		}
		if strings.TrimSpace(request.VerifyCode) == "" {
			ctx.JSON(http.StatusBadRequest, gin.H{"code": "verify_code_required", "message": "请填写邮箱或手机收到的验证码"})
			return
		}
		if err := handler.verifier.VerifyCode(ctx.Request.Context(), "register", identifier, request.VerifyCode); err != nil {
			ctx.JSON(http.StatusBadRequest, gin.H{"code": "verify_code_invalid", "message": "验证码不正确或已过期"})
			return
		}
	}
	result, err := handler.auth.RegisterMerchantWithCodes(ctx.Request.Context(), request.Identifier, request.Password, request.Invite, request.InviteCode, auth.LoginMetadata{
		IPAddress: ctx.ClientIP(),
		UserAgent: ctx.Request.UserAgent(),
	})
	if err != nil {
		if errors.Is(err, auth.ErrMerchantExists) {
			ctx.JSON(http.StatusConflict, gin.H{"code": "merchant_exists", "message": "merchant already exists"})
			return
		}
		if errors.Is(err, auth.ErrInviteCodeInvalid) {
			ctx.JSON(http.StatusBadRequest, gin.H{"code": "invite_code_invalid", "message": "invite code is invalid"})
			return
		}
		if errors.Is(err, auth.ErrWeakPassword) {
			ctx.JSON(http.StatusBadRequest, gin.H{"code": "weak_password", "message": "密码长度需为 8-72 位"})
			return
		}
		if errors.Is(err, auth.ErrMerchantPending) {
			ctx.JSON(http.StatusForbidden, gin.H{"code": "merchant_pending", "message": "账号待审核，审核通过后即可使用"})
			return
		}
		ctx.JSON(http.StatusInternalServerError, gin.H{"code": "internal_error", "message": "internal server error"})
		return
	}
	http.SetCookie(ctx.Writer, &http.Cookie{
		Name:     sessionCookieName,
		Value:    result.Token,
		Path:     "/",
		Expires:  result.Session.ExpiresAt,
		HttpOnly: true,
		Secure:   handler.secureCookie(ctx),
		SameSite: http.SameSiteLaxMode,
	})
	ctx.JSON(http.StatusCreated, handler.sessionPayload(gin.H{
		"expires_at": result.Session.ExpiresAt,
		"merchant": gin.H{
			"id":           result.Merchant.ID,
			"legacy_uid":   result.Merchant.LegacyUID,
			"display_name": result.Merchant.DisplayName,
			"invite_code":  auth.InviteCodeOf(result.Merchant),
			// pending 表示注册审核未通过，前端据此提示「待审核」而不是直接进后台。
			"status": result.Merchant.Status,
		},
	}, result.Token))
}

func (handler *Handler) loginMerchant(ctx *gin.Context) {
	var request loginRequest
	if err := ctx.ShouldBindJSON(&request); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"code": "invalid_request", "message": "invalid request"})
		return
	}
	result, err := handler.auth.LoginMerchant(ctx.Request.Context(), request.Identifier, request.Password, auth.LoginMetadata{
		IPAddress:   ctx.ClientIP(),
		UserAgent:   ctx.Request.UserAgent(),
		CaptchaID:   request.CaptchaID,
		CaptchaCode: request.CaptchaCode,
		TOTPCode:    request.TOTPCode,
	})
	if err != nil {
		if errors.Is(err, auth.ErrMerchantPending) {
			ctx.JSON(http.StatusForbidden, gin.H{"code": "merchant_pending", "message": "账号待审核，审核通过后即可登录"})
			return
		}
		if errors.Is(err, auth.ErrInvalidCredentials) {
			ctx.JSON(http.StatusUnauthorized, gin.H{"code": "invalid_credentials", "message": "invalid credentials"})
			return
		}
		switch {
		case errors.Is(err, auth.ErrCaptchaRequired):
			ctx.JSON(http.StatusBadRequest, gin.H{"code": "captcha_required", "message": "captcha required"})
			return
		case errors.Is(err, auth.ErrCaptchaInvalid):
			ctx.JSON(http.StatusBadRequest, gin.H{"code": "captcha_invalid", "message": "captcha invalid"})
			return
		case errors.Is(err, auth.ErrLockedOut):
			ctx.JSON(http.StatusTooManyRequests, gin.H{"code": "too_many_attempts", "message": "too many failed attempts, try again later"})
			return
		}
		ctx.JSON(http.StatusInternalServerError, gin.H{"code": "internal_error", "message": "internal server error"})
		return
	}
	http.SetCookie(ctx.Writer, &http.Cookie{
		Name:     sessionCookieName,
		Value:    result.Token,
		Path:     "/",
		Expires:  result.Session.ExpiresAt,
		HttpOnly: true,
		Secure:   handler.secureCookie(ctx),
		SameSite: http.SameSiteLaxMode,
	})
	ctx.JSON(http.StatusOK, handler.sessionPayload(gin.H{
		"expires_at": result.Session.ExpiresAt,
		"merchant": gin.H{
			"id":           result.Merchant.ID,
			"legacy_uid":   result.Merchant.LegacyUID,
			"display_name": result.Merchant.DisplayName,
			"invite_code":  auth.InviteCodeOf(result.Merchant),
			// pending 表示注册审核未通过，前端据此提示「待审核」而不是直接进后台。
			"status": result.Merchant.Status,
		},
	}, result.Token))
}

func (handler *Handler) loginAdministrator(ctx *gin.Context) {
	var request loginRequest
	if err := ctx.ShouldBindJSON(&request); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"code": "invalid_request", "message": "invalid request"})
		return
	}
	result, err := handler.auth.LoginAdministrator(ctx.Request.Context(), request.Identifier, request.Password, auth.LoginMetadata{
		IPAddress: ctx.ClientIP(), UserAgent: ctx.Request.UserAgent(),
		CaptchaID: request.CaptchaID, CaptchaCode: request.CaptchaCode, TOTPCode: request.TOTPCode,
	})
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrCaptchaRequired):
			ctx.JSON(http.StatusBadRequest, gin.H{"code": "captcha_required", "message": "captcha required"})
		case errors.Is(err, auth.ErrCaptchaInvalid):
			ctx.JSON(http.StatusBadRequest, gin.H{"code": "captcha_invalid", "message": "captcha invalid"})
		case errors.Is(err, auth.ErrTOTPRequired):
			ctx.JSON(http.StatusUnauthorized, gin.H{"code": "totp_required", "message": "totp code required"})
		case errors.Is(err, auth.ErrTOTPInvalid):
			ctx.JSON(http.StatusUnauthorized, gin.H{"code": "totp_invalid", "message": "totp code invalid"})
		case errors.Is(err, auth.ErrInvalidCredentials):
			ctx.JSON(http.StatusUnauthorized, gin.H{"code": "invalid_credentials", "message": "invalid credentials"})
		default:
			ctx.JSON(http.StatusInternalServerError, gin.H{"code": "internal_error", "message": "internal server error"})
		}
		return
	}
	http.SetCookie(ctx.Writer, &http.Cookie{
		Name: sessionCookieName, Value: result.Token, Path: "/", Expires: result.Session.ExpiresAt,
		HttpOnly: true, Secure: handler.secureCookie(ctx), SameSite: http.SameSiteLaxMode,
	})
	ctx.JSON(http.StatusOK, handler.sessionPayload(gin.H{
		"expires_at":    result.Session.ExpiresAt,
		"administrator": gin.H{"id": result.Administrator.ID, "username": result.Administrator.Username, "display_name": result.Administrator.DisplayName},
	}, result.Token))
}

// Authenticate resolves the session token into a principal. When a database
// handle is supplied it also re-checks a merchant's status on every request: a
// merchant disabled while holding a cookie loses access immediately instead of
// keeping a week long session. The handle is variadic so existing callers keep
// compiling unchanged.
func Authenticate(sessions *session.Service, databases ...*gorm.DB) gin.HandlerFunc {
	var database *gorm.DB
	for _, candidate := range databases {
		if candidate != nil {
			database = candidate
			break
		}
	}
	return func(ctx *gin.Context) {
		token := bearerToken(ctx.GetHeader("Authorization"))
		if token == "" {
			if cookie, err := ctx.Cookie(sessionCookieName); err == nil {
				token = cookie
			}
		}
		identity, err := sessions.Authenticate(ctx.Request.Context(), token)
		if err != nil {
			ctx.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"code": "unauthorized", "message": "authentication required"})
			return
		}
		if database != nil && identity.PrincipalType == model.PrincipalMerchant {
			active, err := merchantActive(ctx.Request.Context(), database, identity.PrincipalID)
			if err != nil {
				// Failing closed is the point: a session whose account cannot be
				// verified must not be treated as a working login.
				slog.Warn("merchant status check failed during authentication", "merchant_id", identity.PrincipalID, "error", err)
				ctx.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"code": "unauthorized", "message": "authentication required"})
				return
			}
			if !active {
				ctx.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"code": "account_disabled", "message": "账号已被禁用"})
				return
			}
		}
		ctx.Set(principalKey, identity)
		ctx.Next()
	}
}

// merchantActive reports whether the merchant behind a session is still active.
// A merchant row that disappeared counts as inactive.
func merchantActive(ctx context.Context, db *gorm.DB, merchantID string) (bool, error) {
	if strings.TrimSpace(merchantID) == "" {
		return false, nil
	}
	var merchant model.Merchant
	if err := db.WithContext(ctx).Select("id", "status").First(&merchant, "id = ?", merchantID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	return merchant.Status == model.StatusActive, nil
}

// writeRegisterRequestError turns a validation failure into a message the signup
// form can show. Only the password bounds are worth naming.
func writeRegisterRequestError(ctx *gin.Context, err error) {
	var invalid validator.ValidationErrors
	if errors.As(err, &invalid) {
		for _, fieldError := range invalid {
			if fieldError.Field() != registerPasswordField {
				continue
			}
			switch fieldError.Tag() {
			case "min", "max":
				ctx.JSON(http.StatusBadRequest, gin.H{"code": "weak_password", "message": "密码长度需为 8-72 位"})
				return
			}
		}
	}
	ctx.JSON(http.StatusBadRequest, gin.H{"code": "invalid_request", "message": "invalid request"})
}

func MustSession(ctx *gin.Context) model.Session {
	return ctx.MustGet(principalKey).(model.Session)
}

func (handler *Handler) me(ctx *gin.Context) {
	identity := MustSession(ctx)
	ctx.JSON(http.StatusOK, gin.H{
		"principal_type": identity.PrincipalType,
		"principal_id":   identity.PrincipalID,
		"session_id":     identity.ID,
		"expires_at":     identity.ExpiresAt,
	})
}

func (handler *Handler) logout(ctx *gin.Context) {
	identity := MustSession(ctx)
	if err := handler.sessions.Revoke(ctx.Request.Context(), identity.ID); err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"code": "internal_error", "message": "internal server error"})
		return
	}
	http.SetCookie(ctx.Writer, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   handler.secureCookie(ctx),
		SameSite: http.SameSiteLaxMode,
	})
	ctx.Status(http.StatusNoContent)
}

func bearerToken(value string) string {
	parts := strings.Fields(value)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return ""
	}
	return parts[1]
}
