package generator

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDecoupleCopiesSharedPackages decouples a module that uses packages of
// the whole project: directly, in a test, and through the contract of a module
// that it depends on. One of them has its proto file beside it.
func TestDecoupleCopiesSharedPackages(t *testing.T) {
	startProject(t, "user", "order")
	copied := map[string]string{
		"internal/modules/order/order_store.go": `package order

import (
	"example.com/app/internal/database"
	"example.com/app/internal/modules/user"
	userpb "example.com/app/internal/modules/user/pb"
	commonpb "example.com/app/proto/common/v1"
)

var _ = []any{database.Open, user.ErrNotFound, userpb.User{}, commonpb.Date{}}
`,
		"internal/modules/order/order_store_test.go": `package order

import _ "example.com/app/internal/database/databasetest"
`,
		"internal/modules/user/pb/user.pb.go": "package userpb\n\ntype User struct{}\n",
		"internal/database/database.go": `package database

import (
	"embed"

	"example.com/app/internal/config"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Open opens the database.
func Open(config.Config) (*embed.FS, error) { return &migrations, nil }
`,
		"internal/database/database_test.go":       "package database_test\n\nimport _ \"example.com/app/internal/database\"\n",
		"internal/database/migrations/001_all.sql": "CREATE TABLE users (id text);\n",
		"internal/database/databasetest/open.go":   "package databasetest\n\nimport _ \"example.com/app/internal/database\"\n",
		"internal/config/config.go":                "package config\n\ntype Config struct{}\n",
		"internal/config/defaults.yaml":            "url: postgres://localhost\n",
		"internal/money/money.go":                  "package money\n\ntype Cents int\n",
		"proto/common/v1/common.pb.go":             "package commonpb\n\ntype Date struct{}\n",
		"proto/common/v1/common.proto":             "syntax = \"proto3\";\n\noption go_package = \"example.com/app/proto/common/v1;commonpb\";\n",
		"proto/user/v1/user.proto":                 "syntax = \"proto3\";\n\noption go_package = \"example.com/app/internal/modules/user/pb;userpb\";\n",
	}
	notCopied := map[string]string{
		"internal/database/seed/seed.go":    "package seed\n",
		"internal/database/seed/users.sql":  "INSERT INTO users VALUES ('1');\n",
		"internal/broker/broker.go":         "package broker\n",
		"internal/modules/user/user_pay.go": "package user\n\nimport \"example.com/app/internal/money\"\n\nfunc (u *User) Balance() money.Cents { return 0 }\n",
	}
	for _, files := range []map[string]string{copied, notCopied} {
		for path, content := range files {
			writeFixture(t, filepath.FromSlash(path), content)
		}
	}
	const main = `package main

import (
	"log"

	"example.com/app/internal/broker"
	"example.com/app/internal/config"
	"example.com/app/internal/database"
	"example.com/app/internal/modules"
)

func main() {
	db, err := database.Open(config.Config{})
	if err != nil {
		log.Fatal(err)
	}
	broker.Watch(db, database.Changes)
	run(db, modules.All())
}
`
	writeFixture(t, filepath.Join("cmd", "main.go"), main)
	writeFixture(t, filepath.Join("cmd", "main_test.go"), strings.Replace(main, "func main()", "func openForTest()", 1))

	var summary bytes.Buffer
	if err := DecoupleModule(&summary, "order", "example.com/app", DecoupleConfig{ModulePath: "example.com/order-service", Output: "output", Port: ":8081", Transport: "http", Router: routerChi}); err != nil {
		t.Fatal(err)
	}
	order := filepath.Join("internal", "modules", "order")
	var copies strings.Builder
	copies.WriteString("  copy   " + order + " → " + filepath.Join("output", order) + "\n")
	for _, path := range []string{
		"internal/database",
		"internal/config",
		"internal/modules/user/pb",
		"proto/common/v1",
		"internal/database/databasetest",
		"internal/money",
		"proto/common/v1/common.proto",
		"proto/user/v1/user.proto",
	} {
		copies.WriteString("  copy   " + filepath.FromSlash(path) + "\n")
	}
	for _, want := range []string{
		copies.String() + "  create ",
		"Set up the copied packages in " + filepath.Join("output", "cmd", "main.go") + ", as this project does in these lines:\n" +
			"       " + filepath.Join("cmd", "main.go") + ":13: db, err := database.Open(config.Config{})\n" +
			"  4. ",
	} {
		if !strings.Contains(summary.String(), want) {
			t.Errorf("summary missing %q:\n%s", want, summary.String())
		}
	}
	if strings.Contains(summary.String(), "warn") {
		t.Errorf("summary warns:\n%s", summary.String())
	}
	for path, content := range copied {
		got, err := os.ReadFile(filepath.Join("output", filepath.FromSlash(path)))
		if err != nil {
			t.Error(err)
			continue
		}
		if want := strings.ReplaceAll(content, "example.com/app/", "example.com/order-service/"); string(got) != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	for path := range notCopied {
		if _, err := os.Stat(filepath.Join("output", filepath.FromSlash(path))); !os.IsNotExist(err) {
			t.Errorf("copied %s: %v", path, err)
		}
	}
	contract, err := os.ReadFile(filepath.Join("output", "internal", "modules", "user", "user_service.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"example.com/order-service/internal/money"`, "func (u *User) Balance() money.Cents"} {
		if !strings.Contains(string(contract), want) {
			t.Errorf("user_service.go missing %q:\n%s", want, contract)
		}
	}
}

// TestDecoupleSaysWhySharedPackagesStay checks packages that the new project
// can't have. It's written all the same, and the report lists the import.
func TestDecoupleSaysWhySharedPackagesStay(t *testing.T) {
	for _, tt := range []struct {
		name, imported string
		files          map[string]string
		link           string // a symlink to outside
		want           string
	}{
		{
			name:     "uses a module without a stand-in",
			imported: "example.com/app/internal/testkit",
			files: map[string]string{
				"internal/testkit/testkit.go":            "package testkit\n\nimport _ \"example.com/app/internal/app\"\n",
				"internal/app/app.go":                    "package app\n\nimport _ \"example.com/app/internal/modules/billing\"\n",
				"internal/modules/billing/billing_mo.go": "package billing\n",
			},
			want: "it uses example.com/app/internal/app: it uses example.com/app/internal/modules/billing, which has no stand-in",
		},
		{
			name:     "in a Go module of its own",
			imported: "example.com/app/lib/money",
			files:    map[string]string{"lib/go.mod": "module example.com/app/lib\n", "lib/money/money.go": "package money\n"},
			want:     "lib is a Go module of its own",
		},
		{
			name:     "in cmd",
			imported: "example.com/app/cmd",
			files:    map[string]string{"cmd/root.go": "package cmd\n"},
			want:     "the new project has files of its own there",
		},
		{
			name:     "in the project's root",
			imported: "example.com/app",
			files:    map[string]string{"app.go": "package app\n"},
			want:     "the new project has files of its own there",
		},
		{
			name:     "doesn't parse",
			imported: "example.com/app/internal/broken",
			files:    map[string]string{"internal/broken/broken.go": "package broken\n\nfunc\n"},
			want:     "parse " + filepath.FromSlash("internal/broken/broken.go") + ": ",
		},
		{
			name:     "has a symlink",
			imported: "example.com/app/internal/web",
			files:    map[string]string{"internal/web/web.go": "package web\n", "internal/web/assets/style.css": "p {}\n"},
			link:     "internal/web/assets/logo.svg",
			want:     "refuse to read non-regular file " + filepath.FromSlash("internal/web/assets/logo.svg"),
		},
		{
			name:     "path that Go doesn't accept",
			imported: "example.com/app//etc",
			want:     `malformed import path "/etc": `,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			startProject(t, "order")
			for path, content := range tt.files {
				writeFixture(t, filepath.FromSlash(path), content)
			}
			if tt.link != "" {
				if err := os.Symlink(t.TempDir(), filepath.FromSlash(tt.link)); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			}
			order := filepath.Join("internal", "modules", "order")
			writeFixture(t, filepath.Join(order, "order_shared.go"), "package order\n\nimport _ \""+tt.imported+"\"\n")
			writeFixture(t, filepath.Join(order, "order_shared_test.go"), "package order\n\nimport _ \""+tt.imported+"\"\n")

			var summary bytes.Buffer
			if err := DecoupleModule(&summary, "order", "example.com/app", DecoupleConfig{ModulePath: "example.com/order-service", Output: "output", Port: ":8081", Transport: "http", Router: routerChi}); err != nil {
				t.Fatal(err)
			}
			if want := "  warn   no copy of " + tt.imported + ": " + tt.want; strings.Count(summary.String(), want) != 1 {
				t.Errorf("summary doesn't have %q once:\n%s", want, summary.String())
			}
			for _, name := range []string{"order_shared.go", "order_shared_test.go"} {
				if want := filepath.Join("output", order, name) + ":3: " + tt.imported + "\n"; !strings.Contains(summary.String(), want) {
					t.Errorf("summary missing %q:\n%s", want, summary.String())
				}
			}
			if strings.Contains(summary.String(), "Set up the copied packages") {
				t.Errorf("summary mentions copied packages:\n%s", summary.String())
			}
			for path := range tt.files {
				if _, err := os.Stat(filepath.Join("output", filepath.FromSlash(path))); !os.IsNotExist(err) {
					t.Errorf("copied %s: %v", path, err)
				}
			}
			if _, err := os.Stat(filepath.Join("output", order, "order_module.go")); err != nil {
				t.Errorf("the module didn't come along: %v", err)
			}
		})
	}
}

// TestDecoupleCopiesAPackageWhoseTestsNeedMore checks that a test can't keep
// the package that it's in from coming along.
func TestDecoupleCopiesAPackageWhoseTestsNeedMore(t *testing.T) {
	startProject(t, "order")
	database := filepath.Join("internal", "database")
	writeFixture(t, filepath.Join("internal", "modules", "order", "order_store.go"), "package order\n\nimport _ \"example.com/app/internal/database\"\n")
	writeFixture(t, filepath.Join(database, "database.go"), "package database\n")
	writeFixture(t, filepath.Join(database, "database_test.go"), "package database_test\n\nimport _ \"example.com/app/internal/modules/billing\"\n")

	var summary bytes.Buffer
	if err := DecoupleModule(&summary, "order", "example.com/app", DecoupleConfig{ModulePath: "example.com/order-service", Output: "output", Port: ":8081", Transport: "http", Router: routerChi}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"  copy   " + database + "\n",
		filepath.Join("output", database, "database_test.go") + ":3: example.com/app/internal/modules/billing\n",
	} {
		if !strings.Contains(summary.String(), want) {
			t.Errorf("summary missing %q:\n%s", want, summary.String())
		}
	}
	if _, err := os.Stat(filepath.Join("output", database, "database.go")); err != nil {
		t.Errorf("the package didn't come along: %v", err)
	}
}
