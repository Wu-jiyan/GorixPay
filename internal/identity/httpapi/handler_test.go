package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gorixpay/internal/identity/auth"
	"gorixpay/internal/identity/model"
	"gorixpay/internal/identity/password"
	"gorixpay/internal/identity/session"
	"gorixpay/internal/platform/config"
	"gorixpay/internal/platform/database"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func TestMerchantLoginMeAndLogout(t *testing.T) {
	db, _, err := database.Open(context.Background(), config.DatabaseConfig{Driver: "sqlite", DSN: "file:http-auth?mode=memory&cache=shared"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.Merchant{}, &model.Session{}); err != nil {
		t.Fatal(err)
	}
	hash, err := password.Hash("SecretPass1")
	if err != nil {
		t.Fatal(err)
	}
	email := "merchant@example.test"
	merchant := model.Merchant{ID: "merchant-1", Email: &email, PasswordHash: &hash, DisplayName: "merchant", Status: model.StatusActive}
	if err := db.Create(&merchant).Error; err != nil {
		t.Fatal(err)
	}
	sessions := session.NewService(db, time.Now)
	router := gin.New()
	// This test authenticates with a bearer token, so the login body has to carry
	// the session token like the non-production wiring does.
	Register(router.Group("/api/v1"), auth.NewService(db, sessions), sessions, WithSessionTokensInBody(true))

	login := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/v1/auth/merchant/login", strings.NewReader(`{"identifier":"merchant@example.test","password":"SecretPass1"}`))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(login, request)
	if login.Code != http.StatusOK {
		t.Fatalf("login: %d %s", login.Code, login.Body.String())
	}
	var loginBody struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &loginBody); err != nil || loginBody.Token == "" {
		t.Fatalf("login response: %s err=%v", login.Body.String(), err)
	}
	sessionCookie := sessionCookieFrom(login)
	if sessionCookie.Value == "" {
		t.Fatalf("login response set no session cookie: %s", login.Body.String())
	}

	me := httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	request.Header.Set("Authorization", "Bearer "+loginBody.Token)
	router.ServeHTTP(me, request)
	if me.Code != http.StatusOK || !strings.Contains(me.Body.String(), `"principal_id":"merchant-1"`) {
		t.Fatalf("me: %d %s", me.Code, me.Body.String())
	}

	logout := httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	request.Header.Set("Authorization", "Bearer "+loginBody.Token)
	router.ServeHTTP(logout, request)
	if logout.Code != http.StatusNoContent {
		t.Fatalf("logout: %d %s", logout.Code, logout.Body.String())
	}

	me = httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	request.Header.Set("Authorization", "Bearer "+loginBody.Token)
	router.ServeHTTP(me, request)
	if me.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token status = %d", me.Code)
	}
}

// TestLoginBodyOmitsTokenByDefault pins the security default: without the
// explicit switch the session travels only in the HttpOnly cookie.
func TestLoginBodyOmitsTokenByDefault(t *testing.T) {
	router, _ := newMerchantRouter(t, "file:http-auth-default-tokenless?mode=memory&cache=shared")
	login := loginMerchantCookie(t, router, "status@example.test", "SecretPass1")
	if strings.Contains(login.Body.String(), `"token"`) {
		t.Fatalf("login body leaked a token: %s", login.Body.String())
	}
	// The cookie still carries the session.
	if sessionCookieFrom(login).Value == "" {
		t.Fatalf("login set no session cookie: %s", login.Body.String())
	}
}

// sessionCookieFrom pulls the session cookie out of a response recorder.
func sessionCookieFrom(recorder *httptest.ResponseRecorder) *http.Cookie {
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Name == sessionCookieName {
			return cookie
		}
	}
	return &http.Cookie{}
}

func TestAuthenticationRejectsMissingAndCookieToken(t *testing.T) {
	db, _, err := database.Open(context.Background(), config.DatabaseConfig{Driver: "sqlite", DSN: "file:http-auth-cookie?mode=memory&cache=shared"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.Merchant{}, &model.Session{}); err != nil {
		t.Fatal(err)
	}
	sessions := session.NewService(db, time.Now)
	router := gin.New()
	Register(router.Group("/api/v1"), auth.NewService(db, sessions), sessions)
	missing := httptest.NewRecorder()
	router.ServeHTTP(missing, httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil))
	if missing.Code != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d", missing.Code)
	}
	request := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "unknown"})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("cookie token status = %d", response.Code)
	}
}

// newMerchantRouter builds the identity routes over a database holding one active
// merchant and returns the router together with that merchant's handle.
func newMerchantRouter(t *testing.T, dsn string) (*gin.Engine, *gorm.DB) {
	t.Helper()
	db, _, err := database.Open(context.Background(), config.DatabaseConfig{Driver: "sqlite", DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.Merchant{}, &model.Session{}); err != nil {
		t.Fatal(err)
	}
	hash, err := password.Hash("SecretPass1")
	if err != nil {
		t.Fatal(err)
	}
	email := "status@example.test"
	merchant := model.Merchant{ID: "merchant-status", Email: &email, PasswordHash: &hash, DisplayName: "status", Status: model.StatusActive}
	if err := db.Create(&merchant).Error; err != nil {
		t.Fatal(err)
	}
	sessions := session.NewService(db, time.Now)
	router := gin.New()
	Register(router.Group("/api/v1"), auth.NewService(db, sessions), sessions)
	return router, db
}

func loginMerchantCookie(t *testing.T, router *gin.Engine, identifier, secret string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/v1/auth/merchant/login",
		strings.NewReader(`{"identifier":"`+identifier+`","password":"`+secret+`"}`))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("login: %d %s", recorder.Code, recorder.Body.String())
	}
	return recorder
}

// TestAuthenticateRejectsDisabledMerchant pins the session re-check: a merchant
// disabled after login loses the cookie's authority on the very next request
// instead of keeping a week long session.
func TestAuthenticateRejectsDisabledMerchant(t *testing.T) {
	router, db := newMerchantRouter(t, "file:http-auth-disabled?mode=memory&cache=shared")
	cookie := sessionCookieFrom(loginMerchantCookie(t, router, "status@example.test", "SecretPass1"))
	if cookie.Value == "" {
		t.Fatal("login set no session cookie")
	}

	me := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	request.AddCookie(cookie)
	router.ServeHTTP(me, request)
	if me.Code != http.StatusOK {
		t.Fatalf("active merchant me: %d %s", me.Code, me.Body.String())
	}

	if err := db.Model(&model.Merchant{}).Where("id = ?", "merchant-status").
		Update("status", model.StatusDisabled).Error; err != nil {
		t.Fatal(err)
	}
	blocked := httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	request.AddCookie(cookie)
	router.ServeHTTP(blocked, request)
	if blocked.Code != http.StatusUnauthorized || !strings.Contains(blocked.Body.String(), "账号已被禁用") {
		t.Fatalf("disabled merchant status=%d body=%s", blocked.Code, blocked.Body.String())
	}
}

// TestRegisterEnforcesPasswordPolicy pins the signup floor: four characters is
// rejected at the HTTP edge and eight is accepted.
func TestRegisterEnforcesPasswordPolicy(t *testing.T) {
	router, _ := newMerchantRouter(t, "file:http-auth-policy?mode=memory&cache=shared")
	short := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register",
		strings.NewReader(`{"identifier":"short@example.test","password":"1234"}`))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(short, request)
	if short.Code != http.StatusBadRequest || !strings.Contains(short.Body.String(), "weak_password") {
		t.Fatalf("short password status=%d body=%s", short.Code, short.Body.String())
	}

	accepted := httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodPost, "/api/v1/auth/register",
		strings.NewReader(`{"identifier":"policy@example.test","password":"12345678"}`))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(accepted, request)
	if accepted.Code != http.StatusCreated {
		t.Fatalf("eight character password status=%d body=%s", accepted.Code, accepted.Body.String())
	}
	if strings.Contains(accepted.Body.String(), `"token"`) {
		t.Fatalf("register body leaked a token: %s", accepted.Body.String())
	}
}
