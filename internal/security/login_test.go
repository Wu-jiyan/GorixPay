package security

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	identityauth "gorixpay/internal/identity/auth"
	identitymodel "gorixpay/internal/identity/model"
	"gorixpay/internal/identity/password"
)

func newAuthService(fixture *fixture) *identityauth.Service {
	return identityauth.NewService(fixture.db, fixture.sessions).WithChallenge(fixture.service)
}

func TestLoginRequiresCaptchaWhenSettingEnabled(t *testing.T) {
	fixture := newFixture(t, "security-login-captcha")
	ctx := context.Background()
	fixture.setCaptchaRequired(t, true)
	authService := newAuthService(fixture)

	if _, err := authService.LoginAdministrator(ctx, testUsername, testPassword, identityauth.LoginMetadata{}); !errors.Is(err, identityauth.ErrCaptchaRequired) {
		t.Fatalf("missing captcha err=%v", err)
	}
	captcha, err := fixture.service.CreateCaptcha(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authService.LoginAdministrator(ctx, testUsername, testPassword, identityauth.LoginMetadata{
		CaptchaID: captcha.ID, CaptchaCode: "ZZZZ",
	}); !errors.Is(err, identityauth.ErrCaptchaInvalid) {
		t.Fatalf("wrong captcha err=%v", err)
	}
	result, err := authService.LoginAdministrator(ctx, testUsername, testPassword, identityauth.LoginMetadata{
		CaptchaID: captcha.ID, CaptchaCode: strings.ToLower(captcha.Code),
	})
	if err != nil || result.Token == "" || result.Administrator.ID != testAdministratorID {
		t.Fatalf("valid login result=%+v err=%v", result, err)
	}
	if _, err := authService.LoginAdministrator(ctx, testUsername, testPassword, identityauth.LoginMetadata{
		CaptchaID: captcha.ID, CaptchaCode: captcha.Code,
	}); !errors.Is(err, identityauth.ErrCaptchaInvalid) {
		t.Fatalf("replayed captcha err=%v", err)
	}
	attempts := fixture.loginAttempts(t)
	if len(attempts) != 4 {
		t.Fatalf("attempts=%d want 4: %+v", len(attempts), attempts)
	}
	successes := 0
	for _, attempt := range attempts {
		if attempt.Identifier != testUsername || attempt.PrincipalType != loginPrincipalAdmin {
			t.Fatalf("attempt=%+v", attempt)
		}
		if attempt.Success {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("success rows=%d want 1", successes)
	}
}

func TestLoginRequiresTOTPWhenEnrolled(t *testing.T) {
	fixture := newFixture(t, "security-login-totp")
	ctx := context.Background()
	authService := newAuthService(fixture)
	secretValue, _, err := fixture.service.SetupTOTP(ctx, testAdministratorID, testUsername)
	if err != nil {
		t.Fatal(err)
	}
	code, err := TOTPCode(secretValue, fixture.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.service.EnableTOTP(ctx, testAdministratorID, code); err != nil {
		t.Fatal(err)
	}
	if _, err := authService.LoginAdministrator(ctx, testUsername, testPassword, identityauth.LoginMetadata{}); !errors.Is(err, identityauth.ErrTOTPRequired) {
		t.Fatalf("missing totp err=%v", err)
	}
	if _, err := authService.LoginAdministrator(ctx, testUsername, testPassword, identityauth.LoginMetadata{TOTPCode: "000000"}); !errors.Is(err, identityauth.ErrTOTPInvalid) {
		t.Fatalf("wrong totp err=%v", err)
	}
	result, err := authService.LoginAdministrator(ctx, testUsername, testPassword, identityauth.LoginMetadata{TOTPCode: code})
	if !errors.Is(err, identityauth.ErrTOTPInvalid) {
		t.Fatalf("replayed enrollment code err=%v, want totp invalid", err)
	}
	// The enrollment code is spent; log in with the next step's code.
	fixture.advance(30 * time.Second)
	loginCode, err := TOTPCode(secretValue, fixture.now)
	if err != nil {
		t.Fatal(err)
	}
	result, err = authService.LoginAdministrator(ctx, testUsername, testPassword, identityauth.LoginMetadata{TOTPCode: loginCode})
	if err != nil || result.Token == "" {
		t.Fatalf("valid totp result=%+v err=%v", result, err)
	}
	// A wrong password must still fail as invalid credentials, not as TOTP.
	if _, err := authService.LoginAdministrator(ctx, testUsername, "wrong-password", identityauth.LoginMetadata{TOTPCode: loginCode}); !errors.Is(err, identityauth.ErrInvalidCredentials) {
		t.Fatalf("wrong password err=%v", err)
	}
	attempts := fixture.loginAttempts(t)
	successes := 0
	for _, attempt := range attempts {
		if attempt.Success {
			successes++
		}
	}
	// Five attempts: missing code, wrong code, replayed code, the successful
	// login, and the wrong password one.
	if len(attempts) != 5 || successes != 1 {
		t.Fatalf("attempts=%d successes=%d", len(attempts), successes)
	}
}

func TestLoginRecordsCredentialFailures(t *testing.T) {
	fixture := newFixture(t, "security-login-failure")
	ctx := context.Background()
	authService := newAuthService(fixture)
	if _, err := authService.LoginAdministrator(ctx, testUsername, "nope-nope", identityauth.LoginMetadata{IPAddress: "203.0.113.9"}); !errors.Is(err, identityauth.ErrInvalidCredentials) {
		t.Fatalf("err=%v", err)
	}
	attempts := fixture.loginAttempts(t)
	if len(attempts) != 1 || attempts[0].Success {
		t.Fatalf("attempts=%+v", attempts)
	}
	if attempts[0].ClientIP == nil || *attempts[0].ClientIP != "203.0.113.9" {
		t.Fatalf("client ip=%v", attempts[0].ClientIP)
	}
}

func TestLoginWithoutChallengeKeepsWorking(t *testing.T) {
	fixture := newFixture(t, "security-login-plain")
	ctx := context.Background()
	authService := identityauth.NewService(fixture.db, fixture.sessions)
	result, err := authService.LoginAdministrator(ctx, testUsername, testPassword, identityauth.LoginMetadata{})
	if err != nil || result.Token == "" {
		t.Fatalf("plain login result=%+v err=%v", result, err)
	}
	if attempts := fixture.loginAttempts(t); len(attempts) != 0 {
		t.Fatalf("plain login must not write attempts: %+v", attempts)
	}
}

// TestLoginLockoutStopsPasswordGuessing pins the rate limit: ten failures lock the
// identifier for the window, and the check runs before the password hash so a
// brute force run cannot use Argon2id as a memory amplifier.
func TestLoginLockoutStopsPasswordGuessing(t *testing.T) {
	fixture := newFixture(t, "security-login-lockout")
	ctx := context.Background()
	authService := newAuthService(fixture)
	for attempt := 0; attempt < maxLoginFailures; attempt++ {
		if _, err := authService.LoginAdministrator(ctx, testUsername, "wrong-password", identityauth.LoginMetadata{}); !errors.Is(err, identityauth.ErrInvalidCredentials) {
			t.Fatalf("attempt %d err=%v", attempt, err)
		}
	}
	// Even the correct password is refused while the lockout is active.
	if _, err := authService.LoginAdministrator(ctx, testUsername, testPassword, identityauth.LoginMetadata{}); !errors.Is(err, identityauth.ErrLockedOut) {
		t.Fatalf("locked login err=%v, want ErrLockedOut", err)
	}
	// After the window passes the account works again.
	fixture.advance(loginLockoutWindow + time.Minute)
	if _, err := authService.LoginAdministrator(ctx, testUsername, testPassword, identityauth.LoginMetadata{}); err != nil {
		t.Fatalf("login after the window err=%v", err)
	}
	// A different identifier is unaffected by another account's failures.
	if _, err := authService.LoginAdministrator(ctx, "someone-else", testPassword, identityauth.LoginMetadata{}); !errors.Is(err, identityauth.ErrInvalidCredentials) {
		t.Fatalf("unrelated identifier err=%v, want invalid credentials", err)
	}
}

// TestLockoutCountsOneMerchantAcrossIdentifierForms pins the normalised counter
// key: one merchant answers to an email, a phone number and a legacy uid, and
// rotating between those spellings must not reset the lockout.
func TestLockoutCountsOneMerchantAcrossIdentifierForms(t *testing.T) {
	fixture := newFixture(t, "security-login-lockout-merchant")
	ctx := context.Background()
	email := "shop@example.test"
	phone := "13900000000"
	legacyUID := int64(7001)
	hash, err := password.Hash(testPassword)
	if err != nil {
		t.Fatal(err)
	}
	merchant := identitymodel.Merchant{
		ID: "merchant-lockout", LegacyUID: &legacyUID, Email: &email, Phone: &phone,
		PasswordHash: &hash, DisplayName: "shop", Status: identitymodel.StatusActive,
		CreatedAt: fixture.now, UpdatedAt: fixture.now,
	}
	if err := fixture.db.Create(&merchant).Error; err != nil {
		t.Fatal(err)
	}
	authService := newAuthService(fixture)
	forms := []string{email, phone, "7001"}
	for attempt := 0; attempt < maxLoginFailures; attempt++ {
		identifier := forms[attempt%len(forms)]
		if _, err := authService.LoginMerchant(ctx, identifier, "wrong-password", identityauth.LoginMetadata{IPAddress: "198.51.100.7"}); !errors.Is(err, identityauth.ErrInvalidCredentials) {
			t.Fatalf("attempt %d with %q err=%v", attempt, identifier, err)
		}
	}
	for _, identifier := range forms {
		if _, err := authService.LoginMerchant(ctx, identifier, testPassword, identityauth.LoginMetadata{IPAddress: "198.51.100.7"}); !errors.Is(err, identityauth.ErrLockedOut) {
			t.Fatalf("login as %q err=%v, want ErrLockedOut", identifier, err)
		}
	}
	attempts := fixture.loginAttempts(t)
	if len(attempts) != maxLoginFailures {
		t.Fatalf("attempts=%d want %d", len(attempts), maxLoginFailures)
	}
	for _, attempt := range attempts {
		if attempt.Identifier != merchantSubjectPrefix+merchant.ID {
			t.Fatalf("identifier not normalised: %+v", attempt)
		}
	}
}

// TestLockoutCountsFailuresPerSourceAddress pins the second dimension: an
// address spraying many accounts is stopped even when none of those accounts
// reaches its own threshold.
func TestLockoutCountsFailuresPerSourceAddress(t *testing.T) {
	fixture := newFixture(t, "security-login-lockout-ip")
	ctx := context.Background()
	authService := newAuthService(fixture)
	sprayIP := "203.0.113.44"
	for index := 0; index < maxClientIPFailures; index++ {
		identifier := fmt.Sprintf("spray-%d", index)
		if _, err := authService.LoginAdministrator(ctx, identifier, "wrong-password", identityauth.LoginMetadata{IPAddress: sprayIP}); !errors.Is(err, identityauth.ErrInvalidCredentials) {
			t.Fatalf("spray attempt %d err=%v", index, err)
		}
	}
	if _, err := authService.LoginAdministrator(ctx, testUsername, testPassword, identityauth.LoginMetadata{IPAddress: sprayIP}); !errors.Is(err, identityauth.ErrLockedOut) {
		t.Fatalf("spraying address err=%v, want ErrLockedOut", err)
	}
	// Another source address with a clean record still logs in.
	if _, err := authService.LoginAdministrator(ctx, testUsername, testPassword, identityauth.LoginMetadata{IPAddress: "203.0.113.45"}); err != nil {
		t.Fatalf("clean address err=%v", err)
	}
}

// TestLockedOutAttemptsAreNotRecorded pins the anti extension rule: each request
// against an already locked account must not add a failure row, otherwise every
// request would push the window forward and the lockout could never end.
func TestLockedOutAttemptsAreNotRecorded(t *testing.T) {
	fixture := newFixture(t, "security-login-lockout-noextend")
	ctx := context.Background()
	authService := newAuthService(fixture)
	clientIP := "192.0.2.10"
	for attempt := 0; attempt < maxLoginFailures; attempt++ {
		if _, err := authService.LoginAdministrator(ctx, testUsername, "wrong-password", identityauth.LoginMetadata{IPAddress: clientIP}); !errors.Is(err, identityauth.ErrInvalidCredentials) {
			t.Fatalf("attempt %d err=%v", attempt, err)
		}
	}
	for attempt := 0; attempt < 5; attempt++ {
		if _, err := authService.LoginAdministrator(ctx, testUsername, "wrong-password", identityauth.LoginMetadata{IPAddress: clientIP}); !errors.Is(err, identityauth.ErrLockedOut) {
			t.Fatalf("locked attempt %d err=%v", attempt, err)
		}
	}
	if attempts := fixture.loginAttempts(t); len(attempts) != maxLoginFailures {
		t.Fatalf("locked attempts extended the window: %d rows, want %d", len(attempts), maxLoginFailures)
	}
	// The lockout still ends with the window that the first failures opened.
	fixture.advance(loginLockoutWindow + time.Minute)
	if _, err := authService.LoginAdministrator(ctx, testUsername, testPassword, identityauth.LoginMetadata{IPAddress: clientIP}); err != nil {
		t.Fatalf("login after the window err=%v", err)
	}
}

// TestLoginAllowedAllowsWhenAuditTableIsUnreadable pins the availability side of
// the audit: a broken login_attempts table is reported and the login proceeds.
func TestLoginAllowedAllowsWhenAuditTableIsUnreadable(t *testing.T) {
	fixture := newFixture(t, "security-login-audit-broken")
	ctx := context.Background()
	if err := fixture.db.Migrator().DropTable(&LoginAttempt{}); err != nil {
		t.Fatal(err)
	}
	if err := fixture.service.LoginAllowed(ctx, loginPrincipalAdmin, testUsername, "192.0.2.20"); err != nil {
		t.Fatalf("unreadable audit table must not lock the account: %v", err)
	}
	authService := newAuthService(fixture)
	if _, err := authService.LoginAdministrator(ctx, testUsername, testPassword, identityauth.LoginMetadata{IPAddress: "192.0.2.20"}); err != nil {
		t.Fatalf("failed audit write must not block a login: %v", err)
	}
}
