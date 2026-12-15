package epay

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// SourceConfig points at the legacy Epay database. MySQL is the production
// shape; SQLite covers forks and the migration fixtures.
type SourceConfig struct {
	Driver string
	DSN    string
}

// TargetConfig points at the GorixPay database that receives the migrated rows.
type TargetConfig struct {
	Driver string
	DSN    string
}

// Options configure one migration run.
type Options struct {
	Source SourceConfig
	Target TargetConfig
	// DryRun performs preflight plus a read-only preview and never writes.
	DryRun bool
	// BatchSize is the number of rows inserted per transaction.
	BatchSize int
	// Sections limits the run to the named mappings. Empty means everything.
	// A partial run does exactly what it says: callers that need a dependency
	// (orders reference merchants) must name it too.
	Sections []string
	// MasterKeyFile is validated when set so the CLI accepts the same flag set
	// as gorixpay itself, and it is also the key used to encrypt migrated
	// channel credentials (same key version the application writes).
	MasterKeyFile string
	// ReportPrefix is the file prefix for the .json and .md reports.
	ReportPrefix string
	// Now is injectable for tests.
	Now func() time.Time
	// Logf receives progress lines; nil silences them.
	Logf func(format string, arguments ...any)
}

const (
	defaultBatchSize = 500
	maxBatchSize     = 10000
)

// knownSections lists the mapping names accepted by Options.Sections, in the
// order Run executes them. Names double as the --only values of the CLI.
var knownSections = []string{
	"merchants",
	"orders",
	"refunds",
	"settlements",
	"transfers",
	"domains",
	"blacklist",
	"settings",
	"paytypes",
	"channels",
}

// normalizeSections lowercases, trims and validates the requested sections.
func normalizeSections(values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	known := map[string]bool{}
	for _, name := range knownSections {
		known[name] = true
	}
	seen := map[string]bool{}
	result := make([]string, 0, len(values))
	for _, value := range values {
		for _, piece := range strings.Split(value, ",") {
			name := strings.ToLower(strings.TrimSpace(piece))
			if name == "" {
				continue
			}
			if !known[name] {
				return nil, fmt.Errorf("未知的迁移段 %q（可选：%s）", name, strings.Join(knownSections, "、"))
			}
			if seen[name] {
				continue
			}
			seen[name] = true
			result = append(result, name)
		}
	}
	if len(result) == 0 {
		return nil, nil
	}
	return result, nil
}

// maxReportSamples bounds how many offending values a report lists.
const maxReportSamples = 5

func normalizeDriver(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

// Validate checks the option set before any database is touched.
func (options Options) Validate() error {
	switch normalizeDriver(options.Source.Driver) {
	case "mysql", "sqlite":
	default:
		return fmt.Errorf("unsupported source driver %q (want mysql or sqlite)", options.Source.Driver)
	}
	if strings.TrimSpace(options.Source.DSN) == "" {
		return errors.New("source DSN is required (--source-dsn)")
	}
	switch normalizeDriver(options.Target.Driver) {
	case "sqlite", "mysql", "postgres":
	default:
		return fmt.Errorf("unsupported target driver %q (want sqlite, mysql or postgres)", options.Target.Driver)
	}
	if strings.TrimSpace(options.Target.DSN) == "" {
		return errors.New("target DSN is required (--target-dsn)")
	}
	if options.BatchSize < 0 {
		return fmt.Errorf("batch size must be positive, got %d", options.BatchSize)
	}
	if options.BatchSize > maxBatchSize {
		return fmt.Errorf("batch size %d exceeds the maximum of %d", options.BatchSize, maxBatchSize)
	}
	if normalizeDriver(options.Source.Driver) == normalizeDriver(options.Target.Driver) &&
		strings.TrimSpace(options.Source.DSN) == strings.TrimSpace(options.Target.DSN) {
		return errors.New("source and target point at the same database")
	}
	return nil
}

func (options Options) batchSize() int {
	if options.BatchSize <= 0 {
		return defaultBatchSize
	}
	return options.BatchSize
}

func (options Options) clock() time.Time {
	if options.Now != nil {
		return options.Now().UTC()
	}
	return time.Now().UTC()
}

// dsnSecretPattern matches the `password=...` / `passwd=...` pairs that keyword
// DSNs carry: the MySQL driver's own parameter list (`?password=...`), libpq
// (`password=...`), the sqlite file: form and the semicolon separated ADO style.
// The value stops at the next separator, so a secret that itself contains `=`
// or a second `password=` inside a query value is masked exactly once.
var dsnSecretPattern = regexp.MustCompile(`(?i)(password|passwd)\s*=\s*[^\s&;]+`)

// redactDSN masks credentials so a report can be shared.
func redactDSN(driver, dsn string) string {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return trimmed
	}
	redacted := trimmed
	// 先处理 driver 自带的写法：mysql 的 user:password@tcp(...)、URL 的
	// scheme://user:password@host/...，再把 keyword 形式（password=xxx）抹掉。
	// 三种写法可以叠在同一个 DSN 里（mysql 的 `...?password=xxx`），所以不能
	// 像原来那样命中一种就提前返回。
	if normalizeDriver(driver) == "mysql" {
		// user:password@tcp(host:port)/db
		at := strings.LastIndex(redacted, "@")
		colon := strings.Index(redacted, ":")
		if at > 0 && colon > 0 && colon < at {
			redacted = redacted[:colon+1] + "***" + redacted[at:]
		}
	} else if parsed, err := url.Parse(redacted); err == nil && parsed.User != nil {
		if _, hasPassword := parsed.User.Password(); hasPassword {
			parsed.User = url.UserPassword(parsed.User.Username(), "***")
			// url.UserPassword 会转义 `*`；报告里回填成可读的 ***。
			redacted = strings.ReplaceAll(parsed.String(), "%2A%2A%2A", "***")
		}
	}
	return dsnSecretPattern.ReplaceAllString(redacted, "password=***")
}
