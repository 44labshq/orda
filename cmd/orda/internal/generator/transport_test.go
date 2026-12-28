package generator

import (
	"bytes"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAddTransportAddsHTTPToAModuleWithoutOne(t *testing.T) {
	for _, router := range []string{routerChi, routerGin} {
		t.Run(router, func(t *testing.T) {
			t.Chdir(t.TempDir())
			addModule(t, "order-item", ModuleConfig{Transport: ModuleTransportNone})
			// Only a method makes a transport, not a function.
			writeFixture(t, filepath.Join("internal", "modules", "orderitem", "routes.go"), "package orderitem\n\nfunc RegisterRoutes() {}\n")
			module := filepath.Join("internal", "modules", "orderitem", "orderitem_module.go")
			before, err := os.ReadFile(module)
			if err != nil {
				t.Fatal(err)
			}

			var output bytes.Buffer
			if err := AddTransport(&output, "order-item", "example.com/app", ModuleConfig{Transport: ModuleTransportHTTP, Router: router}); err != nil {
				t.Fatalf("AddTransport() error = %v", err)
			}
			if want := `Module "order-item" now serves HTTP at /order-item`; !strings.Contains(output.String(), want) {
				t.Errorf("AddTransport() output missing %q:\n%s", want, output.String())
			}

			added, err := os.ReadFile(filepath.Join("internal", "modules", "orderitem", "orderitem_http.go"))
			if err != nil {
				t.Fatal(err)
			}
			want, err := render("orderitem_http.go", transportTemplate(ModuleTransportHTTP, router).tmpl, templateData{
				names:      names{Package: "orderitem", Pascal: "OrderItem", Kebab: "order-item", Camel: "orderItem"},
				ModulePath: "example.com/app",
			})
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(added, want.content) {
				t.Errorf("added HTTP file differs from a generated one:\n%s\nwant:\n%s", added, want.content)
			}
			after, err := os.ReadFile(module)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Errorf("AddTransport() changed the module file")
			}
		})
	}
}

// TestModuleWithFilesThatGoLeavesOut has files that repeat a name for each
// platform, and a script that Go builds only when asked to.
func TestModuleWithFilesThatGoLeavesOut(t *testing.T) {
	startProject(t)
	addModule(t, "user", ModuleConfig{Transport: ModuleTransportNone})
	files := map[string]string{
		"a_script.go":     "//go:build ignore\n\npackage main\n\nfunc main() {}\n",
		"user_darwin.go":  "package user\n\nconst platform = \"macOS\"\n",
		"user_linux.go":   "package user\n\nconst platform = \"Linux\"\n",
		"user_windows.go": "package user\n\nconst platform = \"Windows\"\n",
	}
	for name, content := range files {
		writeFixture(t, filepath.Join("internal", "modules", "user", name), content)
	}
	if err := AddTransport(io.Discard, "user", "example.com/app", ModuleConfig{Transport: ModuleTransportHTTP, Router: routerChi}); err != nil {
		t.Errorf("AddTransport() error = %v", err)
	}
	if err := DecoupleModule(io.Discard, "user", "example.com/app", DecoupleConfig{ModulePath: "example.com/user-service", Output: "output", Port: ":8081", Transport: "http", Router: routerChi}); err != nil {
		t.Fatalf("DecoupleModule() error = %v", err)
	}
	for name, content := range files {
		copied, err := os.ReadFile(filepath.Join("output", "internal", "modules", "user", name))
		if err != nil || string(copied) != content {
			t.Errorf("%s = %q (error %v), want %q", name, copied, err, content)
		}
	}
}

func TestAddTransportAddsGRPCToAnHTTPModule(t *testing.T) {
	if err := checkProtoTools(); err != nil {
		t.Skip(err)
	}
	startProject(t, "user")
	if err := AddTransport(io.Discard, "user", "example.com/app", ModuleConfig{Transport: ModuleTransportGRPC}); err != nil {
		t.Fatalf("AddTransport() error = %v", err)
	}
	// The first gRPC code in the project brings the protoc plugins into
	// go.mod as tools.
	content, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{protocGenGo, protocGenGoGRPC} {
		if !strings.Contains(string(content), tool) {
			t.Errorf("go.mod has no tool %s:\n%s", tool, content)
		}
	}
	for _, path := range []string{
		filepath.Join("proto", "user", "v1", "user.proto"),
		filepath.Join("internal", "modules", "user", "user_grpc.go"),
		filepath.Join("internal", "modules", "user", "user_http.go"),
		filepath.Join("internal", "modules", "user", "pb", "user.pb.go"),
		filepath.Join("internal", "modules", "user", "pb", "user_grpc.pb.go"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected file %q: %v", path, err)
		}
	}
}

func TestAddTransportRefusals(t *testing.T) {
	const oldModule = `package user

import (
	"context"

	"github.com/44labshq/orda"
)

const Name orda.ModuleName = "user"

type Module struct {
	service Service
	handler *HTTPHandler
}

func (m *Module) Init(context.Context, *orda.Deps) error { return nil }
`
	tests := []struct {
		name      string
		transport string
		setup     func(t *testing.T)
		want      string
	}{
		{
			name:      "HTTP the module has",
			transport: ModuleTransportHTTP,
			setup:     generateModule(ModuleTransportHTTP),
			want:      `module "user" already has HTTP: ` + filepath.Join("internal", "modules", "user", "user_http.go") + " declares RegisterRoutes",
		},
		{
			name:      "gRPC the module has",
			transport: ModuleTransportGRPC,
			setup: func(t *testing.T) {
				generateModule(ModuleTransportNone)(t)
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_rpc.go"),
					"package user\n\nimport \"google.golang.org/grpc\"\n\nfunc (m *Module) RegisterGRPC(*grpc.Server) {}\n")
			},
			want: `module "user" already has gRPC: ` + filepath.Join("internal", "modules", "user", "user_rpc.go") + " declares RegisterGRPC",
		},
		{
			name:      "the transport's file",
			transport: ModuleTransportHTTP,
			setup: func(t *testing.T) {
				generateModule(ModuleTransportNone)(t)
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_http.go"), "package user\n")
			},
			want: `can't add HTTP to module "user": ` + filepath.Join("internal", "modules", "user", "user_http.go") + " already exists",
		},
		{
			name:      "a module from orda v0.5",
			transport: ModuleTransportHTTP,
			setup: func(t *testing.T) {
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_module.go"), oldModule)
			},
			want: `module "user" has no logger field, which the new file uses: add "logger *slog.Logger" to the Module struct in ` +
				filepath.Join("internal", "modules", "user", "user_module.go") + ` and set it in Register with "m.logger = deps.Logger"`,
		},
		{
			name:      "no Module struct",
			transport: ModuleTransportHTTP,
			setup: func(t *testing.T) {
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_module.go"), "package user\n\ntype Module = int\n")
			},
			want: `module "user" declares no Module struct, which the new file adds methods to`,
		},
		{
			name:      "no Service interface",
			transport: ModuleTransportHTTP,
			setup: func(t *testing.T) {
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_module.go"), moduleWithContract(""))
			},
			want: `module "user" declares no Service interface, which the new file calls`,
		},
		{
			name:      "no GetByID",
			transport: ModuleTransportHTTP,
			setup: func(t *testing.T) {
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_module.go"), moduleWithContract(
					"type Service interface {\n\tCreate(ctx context.Context, entity *User) error\n}\n"))
			},
			want: `module "user" has no GetByID method in its Service interface in ` +
				filepath.Join("internal", "modules", "user", "user_module.go") + ", which the new file calls",
		},
		{
			name:      "another Create",
			transport: ModuleTransportHTTP,
			setup: func(t *testing.T) {
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_module.go"), moduleWithContract(
					"type Service interface {\n\tCreate(ctx context.Context, input CreateInput) (*User, error)\n\tReader\n}\n\n"+
						"type CreateInput struct{}\n\ntype Reader interface {\n\tGetByID(context.Context, string) (*User, error)\n}\n"))
			},
			want: `module "user" has another Create than the new file calls: it's func(context.Context, CreateInput) (*User, error) in ` +
				filepath.Join("internal", "modules", "user", "user_module.go") + ", not func(context.Context, *User) error. Write this transport by hand",
		},
		{
			name:      "another GetByID",
			transport: ModuleTransportHTTP,
			setup: func(t *testing.T) {
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_module.go"), moduleWithContract(
					"type Service interface {\n\tCreate(ctx context.Context, entity *User) error\n"+
						"\tGetByID(ctx context.Context, tenant, id string) (*User, error)\n}\n"))
			},
			want: `module "user" has another GetByID than the new file calls: it's func(context.Context, string, string) (*User, error)`,
		},
		{
			name:      "an ID that isn't a string",
			transport: ModuleTransportGRPC,
			setup: func(t *testing.T) {
				generateModule(ModuleTransportNone)(t)
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_model.go"), "package user\n\ntype User struct{ ID int64 }\n")
			},
			want: `module "user" has no string field ID in User in ` + filepath.Join("internal", "modules", "user", "user_model.go"),
		},
		{
			name:      "an ID that isn't a string in a type it embeds",
			transport: ModuleTransportGRPC,
			setup: func(t *testing.T) {
				generateModule(ModuleTransportNone)(t)
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_model.go"),
					"package user\n\ntype User struct{ *Record }\n\ntype Record struct{ ID int64 }\n")
			},
			want: `module "user" has no string field ID in User in ` + filepath.Join("internal", "modules", "user", "user_model.go"),
		},
		{
			name:      "another logger",
			transport: ModuleTransportHTTP,
			setup: func(t *testing.T) {
				generateModule(ModuleTransportNone)(t)
				path := filepath.Join("internal", "modules", "user", "user_module.go")
				content, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				changes := strings.NewReplacer("log/slog", "log", "*slog.Logger", "*log.Logger", "deps.Logger", "log.Default()")
				writeFixture(t, path, changes.Replace(string(content)))
			},
			want: `module "user" has another logger than the new file uses: it's *log.Logger in ` +
				filepath.Join("internal", "modules", "user", "user_module.go") + ", not *slog.Logger. Write this transport by hand",
		},
		{
			name:      "a type called ErrNotFound",
			transport: ModuleTransportHTTP,
			setup: func(t *testing.T) {
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_module.go"), moduleWithContract(
					"type Service interface {\n\tCreate(ctx context.Context, entity *User) error\n"+
						"\tGetByID(ctx context.Context, id string) (*User, error)\n}\n\ntype ErrNotFound struct{ ID string }\n"))
			},
			want: `module "user" has no variable ErrNotFound`,
		},
		{
			name:      "no ErrNotFound",
			transport: ModuleTransportGRPC,
			setup: func(t *testing.T) {
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_module.go"), moduleWithContract(
					"type Service interface {\n\tCreate(ctx context.Context, entity *User) error\n"+
						"\tGetByID(ctx context.Context, id string) (*User, error)\n}\n"))
			},
			want: `module "user" has no variable ErrNotFound, which the new file checks for: add var ErrNotFound = errors.New("user not found")`,
		},
		{
			name:      "a name the new file declares",
			transport: ModuleTransportHTTP,
			setup: func(t *testing.T) {
				generateModule(ModuleTransportNone)(t)
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_helpers.go"), "package user\n\nfunc writeJSON() {}\n")
			},
			want: `can't add HTTP to module "user": package user would declare writeJSON twice, in user_helpers.go and user_http.go`,
		},
		{
			name:      "a test helper the new file declares",
			transport: ModuleTransportHTTP,
			setup: func(t *testing.T) {
				generateModule(ModuleTransportNone)(t)
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_test.go"), "package user\n\ntype httpHandler struct{}\n")
			},
			want: "package user would declare httpHandler twice",
		},
		{
			name:      "a missing module",
			transport: ModuleTransportHTTP,
			setup:     func(*testing.T) {},
			want:      `module "user" not found`,
		},
		{
			name:      "no transport",
			transport: ModuleTransportNone,
			setup:     generateModule(ModuleTransportNone),
			want:      `unsupported transport "none": use http or grpc`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("PATH", t.TempDir())
			tt.setup(t)
			before := snapshotFiles(t)

			err := AddTransport(io.Discard, "user", "example.com/app", ModuleConfig{Transport: tt.transport, Router: routerChi})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("AddTransport() error = %v, want %q", err, tt.want)
			}
			if after := snapshotFiles(t); !maps.Equal(before, after) {
				t.Fatalf("AddTransport() changed files when it refused:\nbefore %v\nafter  %v", before, after)
			}
		})
	}
}

// moduleWithContract returns a module file with the Module struct a
// transport file needs, and the given Service declaration.
func moduleWithContract(service string) string {
	return `package user

import (
	"context"

	"github.com/44labshq/orda"
)

type User struct{ ID string }

type Module struct {
	service Service
	logger  orda.Logger
}

` + service + `
var _ context.Context
`
}

func generateModule(transport string) func(t *testing.T) {
	return func(t *testing.T) {
		t.Helper()
		addModule(t, "user", ModuleConfig{Transport: transport, Router: routerChi})
	}
}
