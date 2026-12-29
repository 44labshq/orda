// Package ordagrpc serves the modules of an orda application over gRPC.
//
// A [Transport] owns one gRPC server. It registers the services of every module
// that is a [Module], and leaves other modules alone. It also serves gRPC's
// standard health service, which reports whether the application is ready.
// Only its Check and List methods are implemented, and not Watch.
package ordagrpc

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/44labshq/orda"
	"google.golang.org/grpc"
)

const (
	defaultName = "grpc"
	defaultAddr = ":9999"
)

// Module is implemented by application modules that expose gRPC services.
type Module interface {
	RegisterGRPC(server *grpc.Server)
}

// Config configures a gRPC transport. Addr defaults to ":9999".
//
// When Server is nil, the transport builds one. That server recovers panics in
// RPC handlers, logging them and returning codes.Internal to the client, and
// limits each connection to 1,000 concurrent streams. ServerOptions can add TLS
// credentials, interceptors or keepalive settings, and override the limits.
// Interceptors see the error of a panic and not the panic itself, so logs and
// metrics count it. One that catches panics itself, to report them, needs a
// Server that you build.
//
// A provided Server is used as it is: the transport adds nothing to it, and
// setting ServerOptions as well is an error. Give it UnaryRecovery and
// StreamRecovery to recover panics as the built server does.
//
// Nothing limits how long a client keeps a connection or an unfinished RPC
// open, because a limit would end long streams too. If strangers can reach the
// port, set limits with grpc.KeepaliveParams in ServerOptions, such as
// MaxConnectionIdle and MaxConnectionAge.
//
// When the application stops, RPCs have half of its shutdown time to finish.
// The transport then cancels those that still run, so that a stream can't keep
// the application from closing its database.
type Config struct {
	Name          string
	Addr          string
	Server        *grpc.Server
	ServerOptions []grpc.ServerOption
}

// Transport owns one gRPC server runtime.
type Transport struct {
	config Config

	mu       sync.Mutex
	logger   *slog.Logger
	listener net.Listener // nil until Prepare succeeds
	server   *grpc.Server
	running  bool
	stopping atomic.Bool
	stopOnce sync.Once
	stopErr  error
}

// New creates a gRPC transport from config. Network resources are acquired by
// Prepare when the application starts.
func New(config Config) *Transport {
	return &Transport{config: config}
}

// Name returns the transport's operational name.
func (t *Transport) Name() string {
	return cmp.Or(t.config.Name, defaultName)
}

// Addr returns the address that the transport listens on, a *net.TCPAddr. It
// returns nil before Prepare has succeeded. Don't modify the address.
func (t *Transport) Addr() net.Addr {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.listener == nil {
		return nil
	}
	return t.listener.Addr()
}

// Prepare registers module services and application health, then binds the
// listener before any application runner starts.
func (t *Transport) Prepare(ctx context.Context, deps orda.TransportDeps) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deps.Health == nil {
		return errors.New("grpc transport requires a health evaluator")
	}
	if deps.Logger == nil {
		return errors.New("grpc transport requires a logger")
	}
	if t.config.Server != nil && len(t.config.ServerOptions) > 0 {
		return errors.New("grpc transport accepts Server or ServerOptions, not both")
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.listener != nil {
		return errors.New("grpc transport is already prepared")
	}

	addr := cmp.Or(t.config.Addr, defaultAddr)
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on grpc addr %q: %w", addr, err)
	}
	defer func() {
		if t.listener == nil {
			_ = listener.Close()
		}
	}()

	server := t.config.Server
	if server == nil {
		server = grpc.NewServer(serverOptions(t.Name(), deps.Logger, t.config.ServerOptions)...)
	}
	modules, err := grpcModules(deps.Modules)
	if err != nil {
		return err
	}
	for _, module := range modules {
		module.RegisterGRPC(server)
	}
	registerHealth(server, deps.Health)

	t.logger = deps.Logger
	t.server = server
	t.listener = listener
	return nil
}

// grpcModules returns the modules that expose gRPC services. It refuses a
// RegisterGRPC with another signature, which nothing would call.
func grpcModules(modules []orda.Module) ([]Module, error) {
	var found []Module
	for _, module := range modules {
		if grpcModule, ok := module.(Module); ok {
			found = append(found, grpcModule)
		} else if method, ok := reflect.TypeOf(module).MethodByName("RegisterGRPC"); ok {
			return nil, fmt.Errorf("module %q: incompatible RegisterGRPC signature %v; expected RegisterGRPC(*grpc.Server)",
				module.Name(), method.Type)
		}
	}
	return found, nil
}

// Run serves gRPC until Stop is called or the server fails.
func (t *Transport) Run(context.Context) error {
	t.mu.Lock()
	server, listener, logger := t.server, t.listener, t.logger
	t.running = listener != nil
	t.mu.Unlock()
	if listener == nil {
		return errors.New("grpc transport is not prepared")
	}

	logger.Info("starting grpc server", "transport", t.Name(), "addr", listener.Addr().String())
	err := server.Serve(listener)
	if t.stopping.Load() || errors.Is(err, grpc.ErrServerStopped) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return fmt.Errorf("grpc server: %w", err)
}

// Stop waits for the RPCs that are being served. Halfway to ctx's deadline, it
// closes all connections, which cancels the contexts of those that still run,
// and it stops waiting for them when ctx ends. It is safe to call after Prepare
// even when Run never started.
func (t *Transport) Stop(ctx context.Context) error {
	if ctx == nil {
		return errors.New("grpc stop context is nil")
	}
	t.stopOnce.Do(func() {
		t.stopErr = t.stop(ctx)
	})
	return t.stopErr
}

func (t *Transport) stop(ctx context.Context) error {
	t.stopping.Store(true)

	t.mu.Lock()
	server, listener, logger, running := t.server, t.listener, t.logger, t.running
	t.mu.Unlock()
	if listener == nil {
		return nil
	}
	if !running {
		server.Stop()
		return closeListener(listener)
	}

	done := make(chan struct{})
	go func() {
		server.GracefulStop()
		close(done)
	}()
	if deadline, ok := ctx.Deadline(); ok {
		halfway := time.AfterFunc(time.Until(deadline)/2, func() {
			logger.Warn("grpc connections are still open, cancelling their calls", "transport", t.Name())
			server.Stop()
		})
		defer halfway.Stop()
	}
	select {
	case <-done:
		logger.Info("grpc server stopped gracefully", "transport", t.Name())
		return closeListener(listener)
	case <-ctx.Done():
		logger.Warn("grpc graceful stop timed out, forcing stop", "transport", t.Name())
		// This cancels the handlers' contexts, and doesn't wait for the handlers.
		server.Stop()
		return errors.Join(
			fmt.Errorf("gracefully stop grpc server: %w", ctx.Err()),
			closeListener(listener),
		)
	}
}

func closeListener(listener net.Listener) error {
	if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("close grpc listener: %w", err)
	}
	return nil
}

var _ orda.Transport = (*Transport)(nil)
