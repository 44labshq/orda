package ordahttp

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"

	"github.com/44labshq/orda"
)

// Adapter connects a native router to the HTTP transport. It owns route
// registration, not server configuration or lifecycle. RegisterModules must
// reject incompatible RegisterRoutes signatures before registering any routes.
type Adapter interface {
	http.Handler
	RegisterModules([]orda.Module) error
}

// RouteChecker is an optional Adapter method set. With it, Prepare fails when
// the router has a route that the transport's health endpoints would shadow.
type RouteChecker interface {
	// HasRoute reports whether a route for method is registered with
	// exactly pattern. Patterns compare as written, so a wildcard or
	// parameter route does not match a literal path.
	HasRoute(method, pattern string) bool
}

// RegisterModules validates and registers native HTTP modules for router R.
// Modules without RegisterRoutes are ignored. Adapters use this helper to
// reject a mismatched router without invoking methods through reflection.
func RegisterModules[R any](modules []orda.Module, router R) error {
	type httpModule interface{ RegisterRoutes(R) }
	for _, module := range modules {
		if module == nil {
			return errors.New("http module cannot be nil")
		}
		if _, ok := module.(httpModule); ok {
			continue
		}
		if method, ok := reflect.TypeOf(module).MethodByName("RegisterRoutes"); ok {
			return fmt.Errorf("module %q: incompatible RegisterRoutes signature %v; expected RegisterRoutes(%v)",
				module.Name(), method.Type, reflect.TypeFor[R]())
		}
	}
	for _, module := range modules {
		if httpModule, ok := module.(httpModule); ok {
			registerRoutes(module.Name(), func() { httpModule.RegisterRoutes(router) })
		}
	}
	return nil
}

// registerRoutes adds the module's name to a panic, because routers panic on
// routes that conflict, and only mention the path.
func registerRoutes(module orda.ModuleName, register func()) {
	defer func() {
		recovered := recover()
		if recovered == nil {
			return
		}
		err, ok := recovered.(error)
		if !ok {
			err = fmt.Errorf("%v", recovered)
		}
		panic(fmt.Errorf("module %q: register routes: %w", module, err))
	}()
	register()
}
