package generator

import (
	"go/parser"
	"go/token"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewModuleRejectsNamesThatBreakGeneratedCode(t *testing.T) {
	tests := []struct {
		name, want string
	}{
		{"module", "package module would declare Module twice"},
		{"service", "package service would declare Service twice"},
		{"repository", "package repository would declare Repository twice"},
		{"name", "package name would declare Name twice"},
		{"memory-repository", "would declare MemoryRepository twice"},
		{"err-not-found", "would declare ErrNotFound twice"},
		{"new", "new is predeclared in Go"},
		{"error", "error is predeclared in Go"},
		{"nil", "nil is predeclared in Go"},
		{"main", "Go can't import a package named main"},
		{"init", "Go can't import a package named init"},
		{"log", "cmd/main.go already uses the name log"},
		{"context", "cmd/main.go already uses the name context"},
		{"app", "cmd/main.go already uses the name app"},
		{"orda", "cmd/main.go already uses the name orda"},
		{"chi", "cmd/main.go already uses the name chi"},
		{"gin", "cmd/main.go already uses the name gin"},
		{"grpc", "cmd/main.go already uses the name grpc"},
		{"aux", "Go won't import package aux"},
		{"con", "Go won't import package con"},
		{"nul", "Go won't import package nul"},
		{"com1", "Go won't import package com1"},
		{"go-to", "its package name goto is a Go keyword"},
		{"t", `t_service_test.go would declare t, which hides its import of "example.com/app/internal/modules/t"`},
		{"created", `created_service_test.go would declare created, which hides its import of "example.com/app/internal/modules/created"`},
		{"testing", "testing_service_test.go would import testing and example.com/app/internal/modules/testing under one name, testing"},
		{"errors", "errors_service_test.go would import errors and example.com/app/internal/modules/errors under one name, errors"},
		{"vendor", "Go has rules of its own for a directory named vendor"},
		{"internal", "Go has rules of its own for a directory named internal"},
		{"test-data", "Go has rules of its own for a directory named testdata"},
		{"modules", "it would create internal/modules/modules"},
		{"services", "it would create internal/modules/services"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			err := NewModule(io.Discard, tt.name, "example.com/app", ModuleConfig{Router: routerChi})
			if err == nil || !strings.Contains(filepath.ToSlash(err.Error()), tt.want) {
				t.Fatalf("NewModule(%q) error = %v, want %q", tt.name, err, tt.want)
			}
			assertNothingWritten(t)
		})
	}
}

func TestNewServiceRejectsNamesThatBreakGeneratedCode(t *testing.T) {
	tests := []struct {
		name, want string
	}{
		{"new", "new is predeclared in Go"},
		{"error", "error is predeclared in Go"},
		{"main", "Go can't import a package named main"},
		{"log", "cmd/main.go already uses the name log"},
		{"ctx", "cmd/main.go already uses the name ctx"},
		{"router", "cmd/main.go already uses the name router"},
		{"ordahttp", "cmd/main.go already uses the name ordahttp"},
		{"aux", "Go won't import package aux"},
		{"go-to", "its package name goto is a Go keyword"},
		{"t", `t_service_test.go would declare t, which hides its import of "example.com/app/internal/services/t"`},
		{"service", `service_service_test.go would declare service, which hides its import of "example.com/app/internal/services/service"`},
		{"testing", "testing_service_test.go would import testing and example.com/app/internal/services/testing under one name, testing"},
		{"internal", "Go has rules of its own for a directory named internal"},
		{"services", "it would create internal/services/services"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			err := NewService(io.Discard, tt.name, "example.com/app")
			if err == nil || !strings.Contains(filepath.ToSlash(err.Error()), tt.want) {
				t.Fatalf("NewService(%q) error = %v, want %q", tt.name, err, tt.want)
			}
			assertNothingWritten(t)
		})
	}
}

func TestNamesAreUniqueInAProject(t *testing.T) {
	for _, tt := range []struct{ name, taken, want string }{
		{"module", "internal/modules/orderitem", "module internal/modules/orderitem already exists"},
		{"service", "internal/services/orderitem", "service internal/services/orderitem already exists"},
		{"module from orda v0.5", "internal/modules/order_item", "module internal/modules/order_item already exists"},
		{"service from orda v0.5", "internal/services/order_item", "service internal/services/order_item already exists"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeFixture(t, modulesFile, modulesFileContent)
			writeFixture(t, filepath.Join(filepath.FromSlash(tt.taken), "code.go"), "package order\n")
			before := snapshotFiles(t)
			want := filepath.FromSlash(tt.want)
			if err := NewModule(io.Discard, "order-item", "example.com/app", ModuleConfig{Router: routerChi}); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("NewModule() error = %v, want %q", err, want)
			}
			if err := NewService(io.Discard, "order-item", "example.com/app"); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("NewService() error = %v, want %q", err, want)
			}
			if after := snapshotFiles(t); !maps.Equal(before, after) {
				t.Errorf("files changed: before %v, after %v", before, after)
			}
		})
	}
}

func TestMainNamesComeFromBothMainTemplates(t *testing.T) {
	reserved, err := mainNames()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"main", "context", "log", "os", "signal", "syscall", "orda", "ordahttp", "ordarouter",
		"chi", "gin", "ctx", "cancel", "router", "httpTransport", "app", "ordagrpc", "grpc", "modules",
	} {
		if !reserved[name] {
			t.Errorf("mainNames() is missing %q", name)
		}
	}
}

func TestDeclaredNamesCoversEveryScope(t *testing.T) {
	source := `package user

import "context"

type Entity struct{ Field string }

var Package, other = 1, 2

func (receiver *Entity) Method(param string) (result int) {
	local := 1
	var declared int
	for key, value := range []int{} {
		_, _ = key, value
	}
	switch typed := any(local).(type) {
	default:
		_ = typed
	}
	callback := func(argument int) {}
	_, _, _ = declared, callback, context.Background
	return
}
`
	file, err := parser.ParseFile(token.NewFileSet(), "user.go", source, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	got := declaredNames(file)
	for _, name := range []string{
		"Entity", "Package", "other", "Method", "receiver", "param", "result", "local",
		"declared", "key", "value", "typed", "callback", "argument",
	} {
		if !got[name] {
			t.Errorf("declaredNames() is missing %q", name)
		}
	}
	for _, name := range []string{"Field", "context", "_"} {
		if got[name] {
			t.Errorf("declaredNames() includes %q", name)
		}
	}
}

func TestCheckGeneratedRejectsClashingImports(t *testing.T) {
	tests := []struct {
		name, source, want string
	}{
		{
			name:   "two imports with one name",
			source: "package user_test\n\nimport (\n\t\"errors\"\n\terrors \"example.com/app/internal/modules/errors\"\n)\n",
			want:   `user_test.go would import errors and example.com/app/internal/modules/errors under one name, errors`,
		},
		{
			name:   "an import the package also declares",
			source: "package user\n\nimport \"context\"\n\nvar context = 1\n",
			want:   "user_test.go would import context as context, which package user also declares",
		},
		{
			name:   "a major version suffix",
			source: "package user\n\nimport (\n\t\"github.com/go-chi/chi/v5\"\n\tchi \"example.com/chi\"\n)\n",
			want:   "under one name, chi",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file, err := parseGo("user_test.go", []byte(tt.source))
			if err != nil {
				t.Fatal(err)
			}
			err = checkGenerated([]*projectFile{file})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("checkGenerated() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestRenderFormatsGoSource(t *testing.T) {
	file, err := render("user.go", "package user\nfunc  New( ) {}\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(file.content), "package user\n\nfunc New() {}\n"; got != want {
		t.Fatalf("render() = %q, want %q", got, want)
	}
	if _, err := render("user.go", "package user\nfunc {\n", nil); err == nil {
		t.Fatal("render() error = nil, want a format error for invalid Go")
	}
}

func assertNothingWritten(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("files written for a rejected name: %v", names)
	}
}
