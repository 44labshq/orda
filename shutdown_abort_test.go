package orda

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestShutdownAbortsUnfinishedWork(t *testing.T) {
	for _, kind := range []string{"transport", "module", "service", "module without Stop", "service without Stop", "finalizer runner"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				recorder := &eventRecorder{}
				started := make(chan struct{})
				release := make(chan struct{})
				run := func(context.Context) error {
					close(started)
					<-release
					return nil
				}
				app := New(Config{
					Logger:          slog.New(&logRecorder{recorder: recorder}),
					ShutdownTimeout: 100 * time.Millisecond, FinalizationTimeout: 20 * time.Millisecond,
				})
				registerService(t, app, &fakeService{name: "postgres", recorder: recorder}, As[graphDatabase]())
				registerService(t, app, &fakeFinalizer{fakeService: fakeService{name: "observability", recorder: recorder}})
				module := &fakeModule{name: "todo", imports: []ModuleName{"user"}, recorder: recorder, run: run}
				service := &fakeService{name: "river", recorder: recorder, run: run}
				switch kind {
				case "transport":
					app.transports = []Transport{&fakeTransport{name: "http", run: run}}
				case "module":
					app.RegisterModules(module)
				case "module without Stop":
					app.RegisterModules(struct {
						Module
						Runner
					}{Module: module, Runner: module})
				case "service":
					registerService(t, app, service, DependsOn[graphDatabase]())
				case "service without Stop":
					registerService(t, app, struct {
						Service
						Runner
					}{Service: service, Runner: service}, DependsOn[graphDatabase]())
				case "finalizer runner":
					registerService(t, app, struct {
						Service
						Runner
						Finalizer
					}{Service: service, Runner: service, Finalizer: &fakeFinalizer{fakeService: *service}})
				}
				app.RegisterModules(&fakeModule{name: "user", recorder: recorder})

				startDone := make(chan error, 1)
				go func() { startDone <- app.Start(t.Context()) }()
				<-started
				synctest.Wait()
				stopDone := make(chan error, 8)
				for range cap(stopDone) {
					go func() { stopDone <- app.Stop(t.Context()) }()
				}
				startErr := <-startDone
				if !errors.Is(startErr, ErrShutdownIncomplete) || !errors.Is(startErr, context.DeadlineExceeded) {
					t.Errorf("shutdown error = %v, want incomplete shutdown and deadline", startErr)
				}
				for range cap(stopDone) {
					if err := <-stopDone; err != startErr {
						t.Errorf("concurrent Stop() error = %v, want the original result %v", err, startErr)
					}
				}
				if ready := app.evaluateHealth(t.Context()).Healthy; app.state != appStateAborted || ready {
					t.Errorf("aborted app state = %s, ready = %t", app.state, ready)
				}
				assertNoShutdownCleanup(t, recorder.snapshot())
				if eventIndex(recorder.snapshot(), "log shutdown incomplete") >= 0 {
					t.Error("incomplete shutdown error was logged instead of left for the caller")
				}
				assertContains(t, recorder.snapshot(), "log state aborted")
				if eventIndex(recorder.snapshot(), "stop service postgres") >= 0 {
					t.Error("stopped a dependency while its consumer was still running")
				}
				if strings.HasPrefix(kind, "module") || kind == "transport" {
					if eventIndex(recorder.snapshot(), "stop module user") >= 0 {
						t.Error("stopped an imported module while its consumer was still running")
					}
				}
				if err := app.Stop(t.Context()); err != startErr {
					t.Errorf("repeated Stop() error = %v, want the original result %v", err, startErr)
				}

				close(release)
				synctest.Wait()
				before := recorder.snapshot()
				if err := app.Stop(t.Context()); err != startErr {
					t.Errorf("Stop() after late runner exit = %v, want %v", err, startErr)
				}
				if !reflect.DeepEqual(before, recorder.snapshot()) {
					t.Error("Stop() retried cleanup after an aborted shutdown")
				}
				if err := app.Start(t.Context()); err == nil || !strings.Contains(err.Error(), "aborted state") {
					t.Errorf("Start() after abort = %v, want rejected restart", err)
				}
			})
		})
	}
}

func TestShutdownWaitsBeforeStoppingDependencies(t *testing.T) {
	for _, kind := range []string{"module", "service"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				recorder := &eventRecorder{}
				started := make(chan struct{})
				release := make(chan struct{})
				run := func(context.Context) error {
					close(started)
					<-release
					recorder.add("consumer finished")
					return nil
				}
				app := New(Config{Logger: discardLogger()})
				dependency := "stop service postgres"
				if kind == "service" {
					registerService(t, app, &fakeService{name: "river", recorder: recorder, run: run}, DependsOn[graphDatabase]())
					registerService(t, app, &fakeService{name: "cache", recorder: recorder}, DependsOn[graphDatabase]())
					registerService(t, app, &fakeService{name: "postgres", recorder: recorder}, As[graphDatabase]())
				} else {
					dependency = "stop module user"
					app.RegisterModules(
						&fakeModule{name: "todo", imports: []ModuleName{"user"}, recorder: recorder, run: run},
						&fakeModule{name: "auth", imports: []ModuleName{"user"}, recorder: recorder},
						&fakeModule{name: "user", recorder: recorder},
					)
				}
				startDone := make(chan error, 1)
				go func() { startDone <- app.Start(t.Context()) }()
				<-started
				stopDone := make(chan error, 1)
				go func() { stopDone <- app.Stop(t.Context()) }()
				synctest.Wait()
				if eventIndex(recorder.snapshot(), dependency) >= 0 {
					t.Error("dependency stopped before its consumer finished")
				}
				close(release)
				for _, err := range []error{<-stopDone, <-startDone} {
					if err != nil {
						t.Errorf("shutdown error = %v", err)
					}
				}
				assertBefore(t, recorder.snapshot(), "consumer finished", dependency)
			})
		})
	}
}

func TestShutdownAbortsStopErrors(t *testing.T) {
	for _, kind := range []string{"transport", "module", "service", "service without Run"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				recorder := &eventRecorder{}
				stopErr := errors.New("stop failed")
				stop := func(context.Context) error { return stopErr }
				app := New(Config{Logger: discardLogger()})
				registerService(t, app, &fakeService{name: "postgres", recorder: recorder}, As[graphDatabase]())
				registerService(t, app, &fakeFinalizer{fakeService: fakeService{name: "observability", recorder: recorder}})
				app.RegisterModules(&fakeModule{name: "user", recorder: recorder})
				switch kind {
				case "transport":
					app.transports = []Transport{&fakeTransport{name: "http", stop: stop}}
				case "module":
					app.RegisterModules(&fakeModule{name: "todo", imports: []ModuleName{"user"}, recorder: recorder, stop: stop})
				case "service", "service without Run":
					service := &fakeService{name: "river", recorder: recorder, stop: stop}
					var registered Service = service
					if kind == "service without Run" {
						registered = struct {
							Service
							Stopper
						}{Service: service, Stopper: service}
					}
					registerService(t, app, registered, DependsOn[graphDatabase]())
				}
				startDone := make(chan error, 1)
				go func() { startDone <- app.Start(t.Context()) }()
				synctest.Wait()
				for _, err := range []error{app.Stop(t.Context()), <-startDone} {
					if !errors.Is(err, ErrShutdownIncomplete) || !errors.Is(err, stopErr) {
						t.Errorf("shutdown error = %v, want stop error and incomplete shutdown", err)
					}
				}
				synctest.Wait()
				assertNoShutdownCleanup(t, recorder.snapshot())
				if eventIndex(recorder.snapshot(), "stop service postgres") >= 0 {
					t.Error("stopped dependency after failed consumer stop")
				}
			})
		})
	}
}

// A hook may never return, so orda stops waiting for it.
func TestShutdownLeavesAStuckHookBehind(t *testing.T) {
	const timeout = 10 * time.Second
	for hook, want := range map[string]struct {
		err  string
		wait time.Duration
	}{
		"register":          {`orda: register module "user"`, timeout},
		"init":              {`orda: initialize module "user"`, timeout},
		"prepare":           {`orda: prepare transport "http"`, timeout},
		"stop transport":    {`orda: stop transport "http"`, timeout + stopGrace},
		"stop module":       {`orda: stop module "user"`, timeout + stopGrace},
		"stop service":      {`orda: stop application service "river"`, timeout + stopGrace},
		"close module":      {`orda: close module "user"`, timeout + stopGrace},
		"close service":     {`orda: close application service "river"`, timeout + stopGrace},
		"finalize services": {`orda: finalize application service "traces"`, timeout + stopGrace},
		"close finalizer":   {`orda: close application service "traces"`, timeout + stopGrace},
	} {
		t.Run(hook, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := make(chan struct{})
				release := make(chan struct{})
				stuck := func(context.Context) error {
					close(started)
					<-release
					return nil
				}
				recorder := &eventRecorder{}
				transport := &fakeTransport{name: "http"}
				module := &fakeModule{name: "user", recorder: recorder}
				service := &fakeService{name: "river", recorder: recorder}
				traces := &fakeFinalizer{fakeService: fakeService{name: "traces", recorder: recorder}}
				stuckClose := func() error { return stuck(t.Context()) }
				switch hook {
				case "register":
					module.register = func(*Deps) error { return stuck(t.Context()) }
				case "init":
					module.init = func(ctx context.Context, _ *Deps) error { return stuck(ctx) }
				case "prepare":
					transport.prepare = func(ctx context.Context, _ TransportDeps) error { return stuck(ctx) }
				case "stop transport":
					transport.stop = stuck
				case "stop module":
					module.stop = stuck
				case "stop service":
					service.stop = stuck
				case "close module":
					module.close = stuckClose
				case "close service":
					service.close = stuckClose
				case "finalize services":
					traces.finalize = stuck
				case "close finalizer":
					traces.close = stuckClose
				}
				app := New(Config{
					Logger:          discardLogger(),
					Transports:      []Transport{transport},
					ShutdownTimeout: timeout, FinalizationTimeout: timeout,
				})
				registerService(t, app, &fakeFinalizer{fakeService: fakeService{name: "logs", recorder: recorder}})
				registerService(t, app, service)
				if hook == "finalize services" || hook == "close finalizer" {
					registerService(t, app, traces)
				}
				app.RegisterModules(module)

				ctx, cancel := context.WithCancel(t.Context())
				startDone := make(chan error, 1)
				go func() { startDone <- app.Start(ctx) }()
				synctest.Wait()
				cancel()
				begin := time.Now()
				err := <-startDone
				if !errors.Is(err, ErrShutdownIncomplete) || !strings.Contains(err.Error(), want.err+": still running after its context ended") {
					t.Errorf("Start() error = %v, want an incomplete shutdown that names %s", err, want.err)
				}
				if took := time.Since(begin); took > want.wait {
					t.Errorf("Start() returned after %s, want %s", took, want.wait)
				}
				events := recorder.snapshot()
				close(release)
				synctest.Wait()
				if late := recorder.snapshot(); len(late) != len(events) {
					t.Errorf("events after Start returned: %v", late[len(events):])
				}
				last := map[string]string{
					"close module":      "close module user",
					"close service":     "close service river",
					"finalize services": "finalize service traces",
					"close finalizer":   "close service traces",
				}[hook]
				if last == "" {
					assertNoShutdownCleanup(t, events)
				} else if got := events[len(events)-1]; got != last {
					t.Errorf("orda went on with %q, although %q was still running", got, last)
				}
			})
		})
	}
}

func TestStartupTransportStopFailureAbortsCleanup(t *testing.T) {
	prepareErr := errors.New("prepare failed")
	stopErr := errors.New("stop failed")
	recorder := &eventRecorder{}
	logger := &logRecorder{}
	app := New(Config{
		Logger: slog.New(logger),
		Transports: []Transport{
			&fakeTransport{name: "http", stop: func(context.Context) error { return stopErr }},
			&fakeTransport{name: "grpc", prepare: func(context.Context, TransportDeps) error { return prepareErr }},
		},
	})
	app.RegisterModules(&fakeModule{name: "todo", recorder: recorder})
	registerService(t, app, &fakeFinalizer{fakeService: fakeService{name: "observability", recorder: recorder}})
	err := app.Start(t.Context())
	for _, want := range []error{ErrShutdownIncomplete, prepareErr, stopErr} {
		if !errors.Is(err, want) {
			t.Errorf("Start() error = %v, missing %v", err, want)
		}
	}
	assertNoShutdownCleanup(t, recorder.snapshot())
	if eventIndex(recorder.snapshot(), "stop module todo") >= 0 {
		t.Error("stopped module after transport stop failed")
	}
	if stopResult := app.Stop(t.Context()); stopResult != err {
		t.Errorf("Stop() error = %v, want the original result %v", stopResult, err)
	}
	assertNoErrorLogs(t, logger)
}

func TestWaitForComponentsAcceptsCompletedWorkAfterDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan struct{})
	close(done)
	for range 100 {
		if err := waitForComponents(ctx, done, "runner"); err != nil {
			t.Fatal(err)
		}
	}
}

func assertNoShutdownCleanup(t *testing.T, events []string) {
	t.Helper()
	for _, event := range events {
		if strings.HasPrefix(event, "close ") || strings.HasPrefix(event, "finalize ") || event == "log shutdown complete" || event == "log state closed" {
			t.Errorf("unexpected cleanup after incomplete shutdown: %s", event)
		}
	}
}
