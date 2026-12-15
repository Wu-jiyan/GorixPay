// Command create_admin seeds the first operator account in a local sqlite
// database. It used to ship a hardcoded "admin123" password and print it, which
// made every deployment that ran it guessable. The password is now mandatory and
// supplied from outside: either --password or the ADMIN_PASSWORD environment
// variable. Nothing about the password is echoed back.
//
//	go run scripts/create_admin.go --password "$(cat /run/secrets/admin-password)"
//	ADMIN_PASSWORD='a-long-password' go run scripts/create_admin.go
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	identitymodel "gorixpay/internal/identity/model"
	"gorixpay/internal/identity/password"
	"gorixpay/internal/identity/seed"
	"gorixpay/internal/platform/migrate"
	"gorixpay/migrations"
)

// adminPasswordEnv is the alternative to --password so the secret can come from
// the environment instead of a shell argument that lands in the process list and
// the shell history.
const adminPasswordEnv = "ADMIN_PASSWORD"

func main() {
	plain := flag.String("password", "", "administrator password (or set "+adminPasswordEnv+")")
	flag.Parse()

	value, err := resolvePassword(*plain, os.Getenv(adminPasswordEnv))
	if err != nil {
		fmt.Fprintln(os.Stderr, "create_admin:", err)
		os.Exit(1)
	}

	db, err := gorm.Open(sqlite.Open("gorixpay.db"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	ctx := context.Background()
	if err := (migrate.Runner{DB: db, FS: migrations.Files}).Up(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		os.Exit(1)
	}
	hash, err := password.Hash(value)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	now := time.Now().UTC()
	admin := identitymodel.Administrator{
		ID:           uuid.NewString(),
		Username:     "admin",
		PasswordHash: hash,
		DisplayName:  "Administrator",
		Status:       identitymodel.StatusActive,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := db.WithContext(ctx).Create(&admin).Error; err != nil {
		fmt.Fprintln(os.Stderr, "create:", err)
		os.Exit(1)
	}
	// 只报结果，不回显密码（也不回显 hash）。
	fmt.Printf("Admin created: %s\nUsername: admin\n", admin.ID)
}

// resolvePassword picks the password from the flag, then the environment, and
// refuses to continue without one. A default is exactly what made the shipped
// script a backdoor, so there is none: an empty password is an error, not
// "admin123".
func resolvePassword(flagValue, envValue string) (string, error) {
	value := strings.TrimSpace(flagValue)
	if value == "" {
		value = strings.TrimSpace(envValue)
	}
	if value == "" {
		return "", fmt.Errorf("缺少管理员密码：请用 --password 传入，或通过环境变量 %s 提供", adminPasswordEnv)
	}
	if len(value) < seed.MinPasswordLength {
		return "", fmt.Errorf("管理员密码至少需要 %d 个字符", seed.MinPasswordLength)
	}
	return value, nil
}
