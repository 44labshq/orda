package ordahttp

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/44labshq/orda"
)

type wrongRouterModule struct{ testModule }

func (*wrongRouterModule) RegisterRoutes(*http.ServeMux) {}

func TestIncompatibleModuleFailsBeforeRegisteringRoutes(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	router := newTestRouter()
	valid := &testModule{}
	transport := New(router, Config{Addr: addr})
	err = transport.Prepare(t.Context(), testDeps(valid, &wrongRouterModule{}))
	if err == nil || !strings.Contains(err.Error(), "incompatible RegisterRoutes") {
		t.Fatalf("Prepare() = %v", err)
	}
	if valid.registrations != 0 || len(router.routes) != 0 {
		t.Fatal("routes registered before signature validation")
	}
	listener, err = net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("startup failure retained listener: %v", err)
	}
	listener.Close()
	if err := transport.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

type conflictingModule struct{ testModule }

func (*conflictingModule) Name() orda.ModuleName      { return "account" }
func (*conflictingModule) RegisterRoutes(*testRouter) { panic("/users is already registered") }

func TestPanicOfTheRouterNamesTheModule(t *testing.T) {
	logs := &recordingLogger{}
	app := orda.New(orda.Config{
		Logger:     slog.New(logs),
		Transports: []orda.Transport{New(newTestRouter(), Config{Addr: "127.0.0.1:0"})},
	})
	if err := app.RegisterModules(&testModule{}, &conflictingModule{}); err != nil {
		t.Fatal(err)
	}
	err := app.Start(t.Context())
	if err == nil || !strings.Contains(err.Error(), `module "account": register routes: /users is already registered`) {
		t.Fatalf("Start() error = %v, want one that names the module and the route", err)
	}
	entries := logs.find("recovered panic")
	if len(entries) != 1 || !strings.Contains(fmt.Sprint(entries[0].args["stack"]), "conflictingModule).RegisterRoutes") {
		t.Fatalf("recovered panic logs = %+v, want the stack of RegisterRoutes", entries)
	}
}

func TestRegisterModulesRejectsNil(t *testing.T) {
	if err := RegisterModules([]orda.Module{nil}, newTestRouter()); err == nil {
		t.Fatal("accepted nil module")
	}
}
