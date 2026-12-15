package epay

import (
	"strings"
	"testing"
)

// TestRedactDSNMasksEveryCredentialForm pins the report sanitizer: migration
// reports are meant to be attachable to a ticket, so no DSN flavor may keep a
// password. Keyword DSNs (`password=...`) were the gap: the mysql user:pass@tcp
// and URL userinfo branches both returned unchanged for `?password=secret`, and
// libpq/sqlite keyword strings matched neither branch at all.
func TestRedactDSNMasksEveryCredentialForm(t *testing.T) {
	const secret = "s3cret-pa55"
	for name, testCase := range map[string]struct {
		driver string
		dsn    string
		want   string
	}{
		"mysql-tcp": {
			driver: "mysql",
			dsn:    "gorix:" + secret + "@tcp(127.0.0.1:3306)/gorix?charset=utf8mb4&parseTime=True&loc=UTC",
			want:   "gorix:***@tcp(127.0.0.1:3306)/gorix?charset=utf8mb4&parseTime=True&loc=UTC",
		},
		"mysql-tcp-with-query-password": {
			driver: "mysql",
			dsn:    "gorix:" + secret + "@tcp(127.0.0.1:3306)/gorix?password=" + secret + "&charset=utf8mb4",
			want:   "gorix:***@tcp(127.0.0.1:3306)/gorix?password=***&charset=utf8mb4",
		},
		"url-userinfo": {
			driver: "postgres",
			// pragma: allowlist secret
			dsn:  "postgres://gorix:" + secret + "@127.0.0.1:5432/gorix?sslmode=disable",
			want: "postgres://gorix:***@127.0.0.1:5432/gorix?sslmode=disable",
		},
		"keyword-with-password": {
			driver: "mysql",
			dsn:    "host=127.0.0.1 user=gorix password=" + secret + " dbname=gorix port=3306",
			want:   "host=127.0.0.1 user=gorix password=*** dbname=gorix port=3306",
		},
		"keyword-with-passwd-alias": {
			driver: "mysql",
			dsn:    "host=127.0.0.1 user=gorix passwd=" + secret + " dbname=gorix",
			want:   "host=127.0.0.1 user=gorix password=*** dbname=gorix",
		},
		"keyword-semicolon-separated": {
			driver: "postgres",
			dsn:    "server=127.0.0.1;user id=gorix;password=" + secret + ";database=gorix",
			want:   "server=127.0.0.1;user id=gorix;password=***;database=gorix",
		},
		"keyword-with-spaces-around-equals": {
			driver: "mysql",
			dsn:    "host=127.0.0.1 user=gorix password = " + secret + " dbname=gorix",
			want:   "host=127.0.0.1 user=gorix password=*** dbname=gorix",
		},
		"no-password-sqlite-file": {
			driver: "sqlite",
			dsn:    "file:gorixpay.db?mode=memory&cache=shared",
			want:   "file:gorixpay.db?mode=memory&cache=shared",
		},
		"no-password-mysql-tcp": {
			driver: "mysql",
			dsn:    "gorix@tcp(127.0.0.1:3306)/gorix",
			want:   "gorix@tcp(127.0.0.1:3306)/gorix",
		},
		"no-password-url": {
			driver: "postgres",
			dsn:    "postgres://gorix@127.0.0.1:5432/gorix",
			want:   "postgres://gorix@127.0.0.1:5432/gorix",
		},
		"empty": {
			driver: "mysql",
			dsn:    "   ",
			want:   "",
		},
	} {
		t.Run(name, func(t *testing.T) {
			redacted := redactDSN(testCase.driver, testCase.dsn)
			if redacted != testCase.want {
				t.Fatalf("redactDSN(%q) = %q, want %q", testCase.dsn, redacted, testCase.want)
			}
			if strings.Contains(redacted, secret) {
				t.Fatalf("password leaked through the report DSN: %q", redacted)
			}
		})
	}
}
