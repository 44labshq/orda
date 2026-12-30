package orda

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"
)

const defaultFinalizationTimeout = 5 * time.Second

// App is the application container that manages modules, services, optional
// transports, and their shared lifecycle.
type App struct {
	modules             []Module
	registeredModules   []Module
	initializedModules  []Module
	applicationServices []applicationService
	transports          []Transport
	health              *healthEvaluator
	logger              *slog.Logger
	services            *ServiceRegistry
	moduleScopes        map[ModuleName]*ServiceRegistry
	shutdownTimeout     time.Duration
	finalizationTimeout time.Duration

	lifecycleMu   sync.Mutex
	state         appState
	runtimeCancel context.CancelCauseFunc
	stopContext   context.Context // the first Stop call's, set before stopCh is closed
	stopCh        chan struct{}   // closed by the first Stop call
	shutdownErr   error           // set before stopped is closed
	stopped       chan struct{}   // closed once shutdown has ended
}

// Config configures an App. Logger defaults to JSON on stdout at info level,
// and an empty Transports slice creates a worker-only application.
type Config struct {
	Logger     *slog.Logger
	Transports []Transport
	// ShutdownTimeout bounds shutdown. Zero defaults to 30 seconds. After half
	// of it, the HTTP and gRPC transports cancel the requests that still run.
	// After all of it, orda stops waiting for a hook that hasn't returned, and
	// Start returns ErrShutdownIncomplete.
	//
	// Whatever runs the application should wait longer than that before it kills
	// it. By default, Docker waits 10 seconds, and Kubernetes 30, which include
	// the preStop hook.
	ShutdownTimeout time.Duration
	// FinalizationTimeout caps the shared Finalizer phase. Zero defaults to five
	// seconds. When finalizers exist, up to half the remaining shutdown budget
	// is reserved for them, without extending the overall deadline.
	FinalizationTimeout time.Duration
}

// New creates an App from config.
func New(config Config) *App {
	logger := cmp.Or(config.Logger, newDefaultLogger())
	return &App{
		transports:          slices.Clone(config.Transports),
		health:              newHealthEvaluator(logger),
		logger:              logger,
		services:            NewServiceRegistry(),
		shutdownTimeout:     cmp.Or(config.ShutdownTimeout, defaultShutdownTimeout),
		finalizationTimeout: cmp.Or(config.FinalizationTimeout, defaultFinalizationTimeout),
		state:               appStateNew,
		stopCh:              make(chan struct{}),
		stopped:             make(chan struct{}),
	}
}

// RegisterService registers an application-wide service such as a database,
// broker, or cache before module registration. Registered services contribute
// to readiness by default and are shut down gracefully on exit. Use As to
// expose additional interface contracts, DependsOn to declare lifecycle
// dependencies, and OptionalReadiness for a non-critical dependency whose
// health must remain visible. Call RegisterService before Start: afterwards it
// returns an error, because the service would never be started, health
// checked or closed. It is safe for concurrent use.
func (a *App) RegisterService(svc Service, options ...RegistrationOption) error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	if a.state != appStateNew {
		return fmt.Errorf("orda: register application service: application is %s; register services before Start", a.state)
	}
	registration, err := a.services.registerApplication(svc, options...)
	if err != nil {
		return fmt.Errorf("orda: register application service: %w", err)
	}
	a.applicationServices = append(a.applicationServices, applicationService{
		Service:      svc,
		dependencies: registration.dependencies,
		optional:     registration.optionalReadiness,
	})
	return nil
}

// RegisterModules adds modules to the app. Argument order does not control
// lifecycle order; orda derives that from each module's Imports declaration.
// Call RegisterModules before Start: afterwards it returns an error, because
// the modules would never be started or closed. It is safe for concurrent use.
func (a *App) RegisterModules(modules ...Module) error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	if a.state != appStateNew {
		return fmt.Errorf("orda: register modules: application is %s; register modules before Start", a.state)
	}
	a.modules = append(a.modules, modules...)
	return nil
}

// setup checks the configuration, and puts the services and modules in the
// order of their dependencies.
func (a *App) setup() error {
	if a.shutdownTimeout < 0 {
		return errors.New("shutdown timeout cannot be negative")
	}
	if a.finalizationTimeout < 0 {
		return errors.New("finalization timeout cannot be negative")
	}
	services, err := orderApplicationServices(a.applicationServices, a.services)
	if err != nil {
		return err
	}
	a.applicationServices = services
	modules, imports, err := orderModules(a.modules)
	if err != nil {
		return err
	}
	a.modules = modules
	a.moduleScopes = make(map[ModuleName]*ServiceRegistry, len(modules))
	for _, module := range modules {
		name := module.Name()
		a.moduleScopes[name] = a.services.forModule(name, imports[name])
	}
	for i, transport := range a.transports {
		if isNil(transport) {
			return fmt.Errorf("transport %d is nil", i)
		}
	}
	return nil
}

// registerModules calls Register in dependency order before initialization.
func (a *App) registerModules(ctx context.Context) error {
	for _, mod := range a.modules {
		name := mod.Name()
		a.logger.Info("registering module", "module", name)
		a.registeredModules = append(a.registeredModules, mod)
		deps := a.moduleDeps(mod)
		register := func(context.Context) error { return mod.Register(deps) }
		if err := a.callWithin(ctx, a.shutdownTimeout, "module", string(name), "Register", register); err != nil {
			return fmt.Errorf("orda: register module %q: %w", name, err)
		}
	}
	return nil
}

// initModules calls Init after every module has registered its services.
func (a *App) initModules(ctx context.Context) error {
	for _, mod := range a.registeredModules {
		name := mod.Name()
		a.logger.Info("initializing module", "module", name)
		a.initializedModules = append(a.initializedModules, mod)
		deps := a.moduleDeps(mod)
		init := func(ctx context.Context) error { return mod.Init(ctx, deps) }
		if err := a.callWithin(ctx, a.shutdownTimeout, "module", string(name), "Init", init); err != nil {
			return fmt.Errorf("orda: initialize module %q: %w", name, err)
		}
	}
	return nil
}

func (a *App) moduleDeps(module Module) *Deps {
	return &Deps{
		Logger:   a.logger,
		Services: a.moduleScopes[module.Name()],
	}
}

// closeResources closes the modules, and then the application services that
// aren't Finalizers. Each one closes before those it depends on, so one that's
// still closing when ctx has ended keeps the rest open.
func (a *App) closeResources(ctx context.Context) error {
	var errs []error
	for _, mod := range slices.Backward(a.registeredModules) {
		name := mod.Name()
		a.logger.Info("closing module", "module", name)
		err := a.callClose(ctx, "module", string(name), mod.Close)
		if err != nil {
			errs = append(errs, fmt.Errorf("orda: close module %q: %w", name, err))
		}
		if errors.Is(err, errHookRunning) {
			return errors.Join(errs...)
		}
	}
	for _, svc := range slices.Backward(a.applicationServices) {
		if svc.finalizes() {
			continue
		}
		name := svc.Name()
		a.logger.Info("closing service", "service", name)
		err := a.callClose(ctx, "service", name, svc.Close)
		if err != nil {
			errs = append(errs, fmt.Errorf("orda: close application service %q: %w", name, err))
		}
		if errors.Is(err, errHookRunning) {
			return errors.Join(errs...)
		}
	}
	a.logger.Info("shutdown complete")
	return errors.Join(errs...)
}

// finalizeApplicationServices finalizes and closes each Finalizer. It logs
// nothing, because the logger may write to one of them.
func (a *App) finalizeApplicationServices(ctx context.Context) error {
	var errs []error
	for _, svc := range slices.Backward(a.applicationServices) {
		finalizer, ok := svc.Service.(Finalizer)
		if !ok {
			continue
		}
		name := svc.Name()
		err := a.callWithin(ctx, stopGrace, "service", name, "Finalize", finalizer.Finalize)
		if err != nil {
			errs = append(errs, fmt.Errorf("orda: finalize application service %q: %w", name, err))
		}
		if !errors.Is(err, errHookRunning) {
			err = a.callClose(ctx, "service", name, svc.Close)
			if err != nil {
				errs = append(errs, fmt.Errorf("orda: close application service %q: %w", name, err))
			}
		}
		if errors.Is(err, errHookRunning) {
			return errors.Join(ErrShutdownIncomplete, errors.Join(errs...))
		}
	}
	return errors.Join(errs...)
}
