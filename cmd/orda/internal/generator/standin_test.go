package generator

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// billingModule is a hand-written module whose Service uses what a
// generated one doesn't: an embedded interface, unnamed, variadic and named
// parameters, names that a stub and its receiver would hide, named results,
// methods without an error result, a generic type, a type from another
// package under two names, errors made in each way, and types with methods,
// constants, and what those need.
var billingModule = map[string]string{
	"billing.go": `package billing

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/44labshq/orda"
)

// Name identifies the billing module.
const Name orda.ModuleName = "billing"

// Money is an amount in cents.
type Money int64

type (
	// Limit caps spending.
	Limit struct{ Max Money }

	// Status is an account's state.
	Status string
)

const (
	// StatusOpen is that of an account in use.
	StatusOpen   Status = "open"
	StatusClosed Status = "closed" // for good
)

var chargeable = map[Status]bool{StatusOpen: true}

// Chargeable reports whether an account can be charged.
func (s Status) Chargeable() bool { return chargeable[s] }

// Level is how far an account is trusted.
type Level int

// The levels start at 1.
const (
	LevelNew Level = iota + 1
	LevelTrusted
)

const keySize = 4

const c = 3 // currencies

// LimitError says which limit a charge is over.
type LimitError struct{ Limit Limit }

// Error returns the limit in units.
func (e *LimitError) Error() string { return "over " + units(e.Limit.Max) }

func units(cents Money) string { return fmt.Sprintf("%d.%02d", cents/100, cents%100) }

// Page is one page of results.
type Page[T any] struct {
	Items []T
	Next  string
}

// Reader reads balances.
type Reader interface {
	Balance(context.Context, string) (Money, error)
}

var (
	// ErrClosed reports a closed account.
	ErrClosed = errors.New("account closed")
	// ErrFrozen reports an account that can't be used.
	ErrFrozen = fmt.Errorf("account frozen: %w", errInternal)

	errInternal  = errors.New("internal")
	defaultLimit = Limit{Max: 100}
)

// Service is the billing capability.
type Service interface {
	orda.Service
	Reader
	Open(ctx context.Context, owners ...string) (*Account, error)
	Status(context.Context, string) (Status, time.Time, error)
	Statement(ctx context.Context, id string) (lines map[string]Money, total Money, err error)
	Notify(ctx context.Context, errors []string, fmt string) error
	Touch(c context.Context) error
	Count() int
	Archive(context.Context, [keySize]byte) struct{ OK bool }
	Trust(ctx context.Context, id string) (Level, error)
	History(ctx context.Context) (Page[Account], error)
	Rates(context.Context) ([c]Money, error)
}

// ledger isn't part of the contract.
type ledger struct{ entries map[string]Money }

// NewService isn't part of the contract.
func NewService() Service { return nil }
`,
	"billing_account.go": `package billing

import clock "time"

// Account is a customer's account.
type Account struct {
	ID      string
	Balance Money // in cents
	Opened  clock.Time
	Limits  []Limit
	Recent  Page[Limit]
}
`,
}

// allowEveryImport is for a new project that has every package.
func allowEveryImport(string) error { return nil }

func TestStandInCopiesTheContract(t *testing.T) {
	startProject(t)
	addModule(t, "order-item", ModuleConfig{Transport: ModuleTransportNone})
	for _, tt := range []struct{ transport, envVar, client string }{
		{"http", "ORDER_ITEM_URL", "Timeout: 10 * time.Second"},
		{"grpc", "ORDER_ITEM_ADDR", "insecure.NewCredentials()"},
	} {
		t.Run(tt.transport, func(t *testing.T) {
			standIn, err := newStandIn("orderitem", tt.transport, allowEveryImport)
			if err != nil {
				t.Fatalf("newStandIn() error = %v", err)
			}
			if standIn.envVar != tt.envVar || standIn.display != "order-item" {
				t.Errorf("newStandIn() = %q, %q, want %q, order-item", standIn.envVar, standIn.display, tt.envVar)
			}
			files := map[string]string{}
			for _, file := range standIn.files {
				files[file.path] = string(file.content)
			}
			dir := filepath.Join("internal", "modules", "orderitem")
			for path, wants := range map[string][]string{
				"orderitem_service.go": {
					"// Service is the order-item capability exposed to other modules.\ntype Service interface {",
					"// OrderItem is the module's domain entity.\ntype OrderItem struct {",
					`var ErrNotFound = errors.New("order-item not found")`,
					"\t\"github.com/44labshq/orda\"\n",
				},
				"orderitem_client.go": {
					tt.client,
					"func (c *client) GetByID(ctx context.Context, id string) (*OrderItem, error) {",
					"return nil, fmt.Errorf(\"orderitem.GetByID over ",
				},
				"orderitem_module.go": {
					`const Name orda.ModuleName = "order-item"`,
					`os.Getenv("` + tt.envVar + `")`,
					"return deps.Services.Register(m.service, orda.As[Service]())",
				},
			} {
				content, ok := files[filepath.Join(dir, path)]
				if !ok {
					t.Fatalf("no %s among %v", path, files)
				}
				for _, want := range wants {
					if !strings.Contains(content, want) {
						t.Errorf("%s missing %q:\n%s", path, want, content)
					}
				}
			}
			// Only the contract is copied.
			for _, unwanted := range []string{"Repository", "NewService", "NewMemoryRepository"} {
				if content := files[filepath.Join(dir, "orderitem_service.go")]; strings.Contains(content, unwanted) {
					t.Errorf("orderitem_service.go copies %s:\n%s", unwanted, content)
				}
			}
		})
	}
}

// TestStandInsCompile builds the stand-ins of a generated and a hand-written
// module on their own, and runs a test inside each that checks what a
// stand-in does before its calls are written.
func TestStandInsCompile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping stand-in compilation in short mode")
	}
	t.Setenv("GOWORK", "off")
	root := frameworkRoot(t)
	startProject(t)
	addModule(t, "user", ModuleConfig{Transport: ModuleTransportNone})
	for path, content := range billingModule {
		writeFixture(t, filepath.Join("internal", "modules", "billing", path), content)
	}

	const standInTest = `package PACKAGE

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/44labshq/orda"
)

func TestStandIn(t *testing.T) {
	t.Setenv("ENV", "")
	unset := New()
	err := unset.Register(&orda.Deps{Services: orda.NewServiceRegistry()})
	if err == nil || !strings.Contains(err.Error(), "ENV is not set") {
		t.Fatalf("Register() error = %v, want one naming ENV", err)
	}
	if err := unset.Close(); err != nil {
		t.Errorf("Close() after a failed Register: %v", err)
	}

	t.Setenv("ENV", "ADDRESS")
	module, registry := New(), orda.NewServiceRegistry()
	if err := module.Register(&orda.Deps{Services: registry}); err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	service, err := orda.GetService[Service](registry)
	if err != nil {
		t.Fatal(err)
	}
	if service.Name() != "PACKAGE" {
		t.Errorf("Name() = %q", service.Name())
	}
	CALL
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("stub error = %v, want errors.ErrUnsupported", err)
	}
	if err := module.Health(t.Context()); err != nil {
		t.Errorf("Health() error = %v", err)
	}
	TIMEOUT
	if err := module.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	EXTRA
}
`
	// orda dec writes servers without TLS, and a client has to reach them.
	const grpcTest = `package PACKAGE

import (
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

func TestClientReachesAServerWithoutTLS(t *testing.T) {
	listener, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	healthpb.RegisterHealthServer(server, health.NewServer())
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()

	service, err := NewClient(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	checks := healthpb.NewHealthClient(service.(*client).conn)
	if _, err := checks.Check(t.Context(), &healthpb.HealthCheckRequest{}); err != nil {
		t.Errorf("Check() error = %v", err)
	}
}
`
	for _, transport := range []string{"http", "grpc"} {
		t.Run(transport, func(t *testing.T) {
			workspace := t.TempDir()
			writeFixture(t, filepath.Join(workspace, "go.mod"), `module example.com/standins

go 1.26.10

require github.com/44labshq/orda v0.0.0

replace github.com/44labshq/orda => `+root+"\n")
			address, suffix := "http://localhost:1", "_URL"
			if transport == "grpc" {
				address, suffix = "localhost:1", "_ADDR"
			}
			// A service that hangs must not hang the ones that call it.
			timeout := `if got := service.(*client).http.Timeout; got != 10*time.Second {
		t.Errorf("requests time out after %v, want 10 seconds", got)
	}`
			if transport == "grpc" {
				timeout = `conn := service.(*client).conn
	conn.Connect() // it has a config once it has looked up the address
	var timeout *time.Duration
	for range 500 {
		if timeout = conn.GetMethodConfig("/any.v1.Service/Method").Timeout; timeout != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if timeout == nil || *timeout != 10*time.Second {
		t.Errorf("calls time out after %v, want 10 seconds", timeout)
	}`
			}
			for _, dep := range []struct{ dir, call, extra string }{
				{"user", `_, err = service.GetByID(t.Context(), "1")`, ""},
				{"billing", `_, _, err = service.Status(t.Context(), "1")`, `if !StatusOpen.Chargeable() || StatusClosed.Chargeable() {
		t.Error("the copy of Chargeable is wrong")
	}
	if LevelTrusted != 2 {
		t.Errorf("LevelTrusted = %d", LevelTrusted)
	}
	if got := (&LimitError{Limit: Limit{Max: 250}}).Error(); got != "over 2.50" {
		t.Errorf("Error() = %q", got)
	}
	if !errors.Is(ErrFrozen, errInternal) {
		t.Errorf("ErrFrozen = %v", ErrFrozen)
	}
	defer func() {
		if recover() == nil {
			t.Error("Count() didn't panic")
		}
	}()
	service.Count()`},
			} {
				standIn, err := newStandIn(dep.dir, transport, allowEveryImport)
				if err != nil {
					t.Fatalf("newStandIn(%s) error = %v", dep.dir, err)
				}
				for _, file := range standIn.files {
					writeFixture(t, filepath.Join(workspace, file.path), string(file.content))
				}
				test := strings.NewReplacer(
					"PACKAGE", dep.dir,
					"ENV", strings.ToUpper(dep.dir)+suffix,
					"ADDRESS", address,
					"CALL", dep.call,
					"TIMEOUT", timeout,
					"EXTRA", dep.extra,
				).Replace(standInTest)
				writeFixture(t, filepath.Join(workspace, "internal", "modules", dep.dir, "standin_test.go"), test)
				if transport == "grpc" {
					writeFixture(t, filepath.Join(workspace, "internal", "modules", dep.dir, "grpc_test.go"), strings.ReplaceAll(grpcTest, "PACKAGE", dep.dir))
				}
			}
			for _, args := range [][]string{
				{"mod", "tidy"},
				{"vet", "./..."},
				{"test", "-count=1", "./..."},
			} {
				if err := runGo(workspace, args...); err != nil {
					t.Fatalf("go %s in the stand-ins: %v", strings.Join(args, " "), err)
				}
			}
			client, err := os.ReadFile(filepath.Join(workspace, "internal", "modules", "billing", "billing_client.go"))
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{
				"func (c *client) Notify(ctx context.Context, _ []string, _ string) error {",
				"func (*client) Touch(c context.Context) error {",
				"func (c *client) Statement(ctx context.Context, id string) (lines map[string]Money, total Money, err error) {",
				"return \"\", *new(time.Time), fmt.Errorf(",
				"return Page[Account]{}, fmt.Errorf(",
				"func (c *client) Archive(context.Context, [keySize]byte) struct{ OK bool } {\n\tpanic(fmt.Errorf(",
				"func (*client) Rates(context.Context) ([c]Money, error) {\n\treturn [c]Money{}, fmt.Errorf(",
			} {
				if !strings.Contains(string(client), want) {
					t.Errorf("billing_client.go missing %q:\n%s", want, client)
				}
			}
			service, err := os.ReadFile(filepath.Join(workspace, "internal", "modules", "billing", "billing_service.go"))
			if err != nil {
				t.Fatal(err)
			}
			for _, unwanted := range []string{"ledger", "NewService", "defaultLimit"} {
				if strings.Contains(string(service), unwanted) {
					t.Errorf("billing_service.go copies %s:\n%s", unwanted, service)
				}
			}
		})
	}
}

// TestStandInKeepsValuesAndImportNames copies constants that get their value
// from their place in a group, where a wrong copy can still compile, and a
// package that isn't named like the end of its path.
func TestStandInKeepsValuesAndImportNames(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, filepath.Join("internal", "modules", "ledger", "ledger.go"), `package ledger

import "gopkg.in/yaml.v3"

type Size int

const (
	Small Size = 10 * (iota + 1)
	Large Size = 10 * (iota + 1)
)

type Shape string

const (
	Round Shape = "round"
	Circle
)

type Service interface{ Get(yaml.Node) (Size, Shape) }
`)
	standIn, err := newStandIn("ledger", "http", allowEveryImport)
	if err != nil {
		t.Fatalf("newStandIn() error = %v", err)
	}
	contract := string(standIn.files[0].content)
	for _, want := range []string{
		"yaml \"gopkg.in/yaml.v3\"\n",
		"const (\n\tSmall Size = 10 * (iota + 1)\n\tLarge Size = 10 * (iota + 1)\n)\n",
		"const (\n\tRound Shape = \"round\"\n\tCircle\n)\n",
	} {
		if !strings.Contains(contract, want) {
			t.Errorf("the contract misses %q:\n%s", want, contract)
		}
	}
}

func TestNewStandInRejectsWhatItCantCopy(t *testing.T) {
	for _, tt := range []struct{ name, source, want string }{
		{"no service", "package ledger\n\ntype Entry struct{}\n", "it has no Service interface"},
		{"service struct", "package ledger\n\ntype Service struct{}\n", "its Service is not an interface"},
		{
			"foreign interface",
			"package ledger\n\nimport \"io\"\n\ntype Service interface{ io.Closer }\n",
			"its Service embeds io.Closer, whose methods orda can't read",
		},
		{
			"name the stand-in declares",
			"package ledger\n\ntype client struct{}\n\ntype Service interface{ Get() *client }\n",
			"would declare client twice",
		},
		{
			"method without a receiver",
			"package ledger\n\nfunc () Total() int { return 0 }\n",
			"it has no Service interface",
		},
		{
			"unclear import",
			"package ledger\n\nimport (\n\t\"example.com/yaml-a\"\n\t\"example.com/yaml-b\"\n)\n\ntype Service interface{ Get() yaml.Node }\n",
			"ledger.go uses yaml, but orda can't tell which import that is",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeFixture(t, filepath.Join("internal", "modules", "ledger", "ledger.go"), tt.source)
			if _, err := newStandIn("ledger", "http", allowEveryImport); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("newStandIn() error = %v, want %q", err, tt.want)
			}
		})
	}
}

// TestStandInsFitTheNewProject decouples a module whose dependency's contract
// uses another dependency, and has methods that need more than the new
// project gets.
func TestStandInsFitTheNewProject(t *testing.T) {
	startProject(t, "user", "order")
	writeFixture(t, filepath.Join("internal", "audit", "audit.go"), "package audit\n\nimport _ \"example.com/app/internal/modules/ledger\"\n")
	writeFixture(t, filepath.Join("internal", "modules", "basket", "basket.go"), `package basket

import (
	_ "embed"

	"example.com/app/internal/audit"
	"example.com/app/internal/modules/user"
)

type Service interface{ Get(id string) (*Basket, error) }

type Basket struct {
	Owner *user.User
	Kind  Kind
}

func (b *Basket) Audit() { audit.Log(b.Owner.ID) }

func (b *Basket) Summary() string { return b.toRecord().Text }

func (b *Basket) toRecord() audit.Record { return audit.Record{} }

func (b *Basket) OwnerID() string { return b.Owner.ID }

type Kind string

//go:embed kinds.txt
var kinds string

func (k Kind) Valid() bool { return kinds == string(k) }
`)
	writeFixture(t, filepath.Join("internal", "modules", "order", "order_basket.go"), `package order

import (
	"example.com/app/internal/modules/basket"
	"example.com/app/internal/modules/user"
)

func owner(b *basket.Basket) *user.User { return b.Owner }
`)
	var summary bytes.Buffer
	if err := DecoupleModule(&summary, "order", "example.com/app", DecoupleConfig{ModulePath: "example.com/order-service", Output: "output", Port: ":8081", Transport: "http", Router: routerChi}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"  warn   the stand-in for basket has no Basket.Audit: it uses example.com/app/internal/audit: it uses example.com/app/internal/modules/ledger, which has no stand-in\n",
		"  warn   the stand-in for basket has no Basket.Summary: it uses Basket.toRecord, which can't be copied: it uses example.com/app/internal/audit: ",
		"  warn   the stand-in for basket has no Kind.Valid: it uses kinds, which has no initial value\n",
	} {
		if !strings.Contains(summary.String(), want) {
			t.Errorf("summary missing %q:\n%s", want, summary.String())
		}
	}
	if warnings := strings.Count(summary.String(), "warn"); warnings != 3 {
		t.Errorf("summary has %d warnings, want 3:\n%s", warnings, summary.String())
	}
	content, err := os.ReadFile(filepath.Join("output", "internal", "modules", "basket", "basket_service.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"\"example.com/order-service/internal/modules/user\"", "func (b *Basket) OwnerID() string"} {
		if !strings.Contains(string(content), want) {
			t.Errorf("basket_service.go missing %q:\n%s", want, content)
		}
	}
}

func TestDecoupleWarnsAboutADependencyWithoutAStandIn(t *testing.T) {
	startProject(t, "order")
	writeFixture(t, filepath.Join("internal", "modules", "ledger", "ledger.go"), "package ledger\n\ntype Entry struct{}\n")
	writeFixture(t, filepath.Join("internal", "modules", "order", "order_ledger.go"), `package order

import "example.com/app/internal/modules/ledger"

var _ ledger.Entry
`)
	var summary bytes.Buffer
	if err := DecoupleModule(&summary, "order", "example.com/app", DecoupleConfig{ModulePath: "example.com/order-service", Output: "output", Port: ":8081", Transport: "http", Router: routerChi}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"  warn   no stand-in for ledger: it has no Service interface\n",
		": example.com/app/internal/modules/ledger\n",
	} {
		if !strings.Contains(summary.String(), want) {
			t.Errorf("summary missing %q:\n%s", want, summary.String())
		}
	}
	if _, err := os.Stat(filepath.Join("output", "internal", "modules", "ledger")); !os.IsNotExist(err) {
		t.Errorf("wrote a stand-in for ledger: %v", err)
	}
}

// TestDecoupledModuleUsesItsStandIns decouples a module that depends on
// another as modules do, through Imports, Init and the other's types and
// errors, and on packages of the whole project. Then it builds, vets and tests
// the result.
func TestDecoupledModuleUsesItsStandIns(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping decoupled project compilation in short mode")
	}
	t.Setenv("GOWORK", "off")
	root := frameworkRoot(t)
	for _, tt := range []struct{ transport, envVar string }{
		{"http", "USER_URL"},
		{"grpc", "USER_ADDR"},
	} {
		t.Run(tt.transport, func(t *testing.T) {
			startProject(t)
			cfg := ModuleConfig{Router: routerChi}
			if tt.transport == "grpc" {
				cfg.Transport = ModuleTransportNone
			}
			for _, name := range []string{"user", "order"} {
				addModule(t, name, cfg)
			}
			if tt.transport == "grpc" {
				writeFixture(t, filepath.Join("internal", "modules", "order", "order_grpc.go"), `package order

import "google.golang.org/grpc"

func (*Module) RegisterGRPC(*grpc.Server) {}
`)
			}
			useUserInOrder(t)
			useSharedPackagesInOrder(t)

			var summary bytes.Buffer
			if err := DecoupleModule(&summary, "order", "example.com/app", DecoupleConfig{ModulePath: "example.com/order-service", Output: "output", Port: ":8081", Transport: tt.transport, Router: routerChi, LocalOrda: root}); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(summary.String(), "warn") {
				t.Errorf("summary warns:\n%s", summary.String())
			}
			if want := "and set " + tt.envVar + " to its address."; !strings.Contains(summary.String(), want) {
				t.Errorf("summary missing %q:\n%s", want, summary.String())
			}
			for path, wants := range map[string][]string{
				filepath.Join("internal", "modules", "order", "order_module.go"): {`"example.com/order-service/internal/modules/user"`},
				filepath.Join("internal", "modules", "order", "order_users.go"):  {`"example.com/order-service/internal/modules/user"`},
				modulesFile: {`"example.com/order-service/internal/modules/user"`, "order.New(),\n\t\tuser.New(),\n"},
			} {
				content, err := os.ReadFile(filepath.Join("output", path))
				if err != nil {
					t.Fatal(err)
				}
				for _, want := range wants {
					if !strings.Contains(string(content), want) {
						t.Errorf("%s missing %q:\n%s", path, want, content)
					}
				}
			}
			for _, args := range [][]string{
				{"mod", "tidy"},
				{"build", "./..."},
				{"vet", "./..."},
				{"test", "-count=1", "./..."},
			} {
				if err := runGo("output", args...); err != nil {
					t.Fatalf("go %s in the decoupled service: %v", strings.Join(args, " "), err)
				}
			}
		})
	}
}

// useUserInOrder makes the generated order module depend on the user
// module: it imports it, resolves its service in Init, and uses its types
// and errors.
func useUserInOrder(t *testing.T) {
	t.Helper()
	path := filepath.Join("internal", "modules", "order", "order_module.go")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	updated := string(content)
	for _, edit := range []struct{ old, new string }{
		{"\t\"github.com/44labshq/orda\"\n)", "\t\"github.com/44labshq/orda\"\n\n\t\"example.com/app/internal/modules/user\"\n)"},
		{"\tlogger  *slog.Logger\n}", "\tlogger  *slog.Logger\n\tusers   user.Service\n}"},
		{"Imports() []orda.ModuleName { return nil }", "Imports() []orda.ModuleName { return []orda.ModuleName{user.Name} }"},
		{"func (m *Module) Init(context.Context, *orda.Deps) error { return nil }", `func (m *Module) Init(_ context.Context, deps *orda.Deps) error {
	users, err := orda.GetService[user.Service](deps.Services)
	if err != nil {
		return err
	}
	m.users = users
	return nil
}`},
	} {
		if !strings.Contains(updated, edit.old) {
			t.Fatalf("%s has no %q:\n%s", path, edit.old, updated)
		}
		updated = strings.Replace(updated, edit.old, edit.new, 1)
	}
	writeFixture(t, path, updated)
	writeFixture(t, filepath.Join("internal", "modules", "order", "order_users.go"), `package order

import (
	"context"
	"errors"

	"example.com/app/internal/modules/user"
)

// owner returns the user who placed an order, or user.ErrNotFound.
func (m *Module) owner(ctx context.Context, id string) (*user.User, error) {
	found, err := m.users.GetByID(ctx, id)
	if errors.Is(err, user.ErrNotFound) {
		return nil, err
	}
	return found, err
}
`)
}

// useSharedPackagesInOrder makes the order module use an application service
// that embeds a file, and gives both modules a type of another package.
func useSharedPackagesInOrder(t *testing.T) {
	t.Helper()
	if err := NewService(io.Discard, "store", "example.com/app"); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		"internal/money/money.go":                        "// Package money has the type of every price.\npackage money\n\n// Cents is an amount of money.\ntype Cents int\n",
		"internal/services/store/migrations/001_all.sql": "CREATE TABLE orders (id text);\n",
		"internal/services/store/store_schema.go": `package store

import _ "embed"

// Schema creates the tables.
//
//go:embed migrations/001_all.sql
var Schema string
`,
		"internal/modules/user/user_balance.go": `package user

import "example.com/app/internal/money"

// Balance returns what the user has paid in.
func (u *User) Balance() money.Cents { return 0 }
`,
		"internal/modules/order/order_store.go": `package order

import (
	"example.com/app/internal/modules/user"
	"example.com/app/internal/money"
	"example.com/app/internal/services/store"
)

// canPay reports whether a user can pay an order.
func canPay(u *user.User, total money.Cents) bool { return u.Balance() >= total }

var orders store.Service = store.New()
`,
		"internal/modules/order/order_store_test.go": `package order

import (
	"strings"
	"testing"

	"example.com/app/internal/modules/user"
	"example.com/app/internal/services/store"
)

func TestSharedPackages(t *testing.T) {
	if !strings.HasPrefix(store.Schema, "CREATE TABLE") {
		t.Errorf("Schema = %q", store.Schema)
	}
	if orders.Name() != store.Name || !canPay(&user.User{}, 0) {
		t.Error("the shared packages don't work")
	}
}
`,
	} {
		writeFixture(t, filepath.FromSlash(path), content)
	}
}

func TestDecoupleReportsWhatTheStandInsLack(t *testing.T) {
	startProject(t, "user", "order")
	writeFixture(t, filepath.Join("internal", "modules", "order", "order_users.go"), `package order

import (
	"example.com/app/internal/modules/user"
	userpb "example.com/app/internal/modules/user/pb"
)

func users() user.Service {
	return user.NewService(user.NewMemoryRepository())
}

func shadowed() string {
	user := struct{ Email string }{}
	return user.Email
}

var _ *userpb.User
`)
	writeFixture(t, filepath.Join("internal", "modules", "order", "order_alias_test.go"), `package order

import u "example.com/app/internal/modules/user"

var _ = u.NewMemoryRepository
var _ u.User
`)
	var summary bytes.Buffer
	if err := DecoupleModule(&summary, "order", "example.com/app", DecoupleConfig{ModulePath: "example.com/order-service", Output: "output", Port: ":8081", Transport: "http", Router: routerChi}); err != nil {
		t.Fatal(err)
	}
	users := filepath.Join("output", "internal", "modules", "order", "order_users.go")
	for _, want := range []string{
		"  warn   copied Go files use what the stand-ins don't declare:\n",
		users + ":9: user.NewService\n",
		users + ":9: user.NewMemoryRepository\n",
		filepath.Join("output", "internal", "modules", "order", "order_alias_test.go") + ":5: u.NewMemoryRepository\n",
		// Rewriting the user import sorts it after this one.
		users + ":4: example.com/app/internal/modules/user/pb\n",
		"Add what the lines listed above use to the stand-ins, or change those lines.",
	} {
		if !strings.Contains(summary.String(), want) {
			t.Errorf("summary missing %q:\n%s", want, summary.String())
		}
	}
	for _, unwanted := range []string{"user.Service", "user.Email", "u.User", ": example.com/app/internal/modules/user\n"} {
		if strings.Contains(summary.String(), unwanted) {
			t.Errorf("summary reports %q:\n%s", unwanted, summary.String())
		}
	}
}
