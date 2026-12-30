// Package ordahttp serves the modules of an orda application over HTTP.
//
// A [Transport] owns one HTTP server. An [Adapter] connects it to the router
// that the modules use: package adapters/chi is for chi, and adapters/gin for
// gin. Modules without routes are left alone.
//
// The transport also answers the health endpoints, recovers panics in handlers
// and limits the size of request bodies. See [Config] and [HealthConfig].
package ordahttp

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/44labshq/orda"
)

const (
	defaultName              = "http"
	defaultAddr              = ":8888"
	defaultReadHeaderTimeout = 5 * time.Second
	defaultReadTimeout       = time.Minute
	defaultIdleTimeout       = 2 * time.Minute
	// defaultMaxBodyBytes matches gRPC's default maximum message size.
	defaultMaxBodyBytes = 4 << 20

	// cutOffDelay is how long a cancelled request has to end before Stop closes
	// its connection.
	cutOffDelay = time.Second
)

// Middleware wraps an HTTP handler.
type Middleware func(http.Handler) http.Handler

// Config configures an HTTP transport. Addr defaults to ":8888".
//
// A framework-created server allows 5 seconds to read request headers, 60
// seconds to read a whole request and 2 minutes of idle keep-alive, and writes
// net/http's own errors to the application logger. A handler that streams a long
// request body can lift its read deadline with
// http.NewResponseController(w).SetReadDeadline(time.Time{}).
//
// It sets no WriteTimeout, which would cut streaming responses short. So a
// client that stops reading a long response keeps its handler waiting until the
// application stops, unless the handler gives each write a deadline with
// http.NewResponseController(w).SetWriteDeadline. Lift it again after the write:
// it also ends a stream that has nothing to send when it passes.
//
// When Server is provided, the transport owns its lifecycle, sets its Addr and
// Handler, and leaves all other settings unchanged. It serves HTTPS if
// Server.TLSConfig has a certificate, and plain HTTP otherwise; setting TLS as
// well is an error. Set the time limits above on it too: net/http has none of
// its own, and then a client that never finishes its request keeps its
// connection forever. If a load balancer in front keeps unused connections for
// more than 2 minutes, set an even longer IdleTimeout: otherwise a request now
// and then arrives on a connection that has just been closed.
//
// Whichever server is used, every request passes through panic recovery and
// the MaxBodyBytes limit. A panicking handler is logged with its stack and
// answered with 500, unless its response has already begun: then the client
// gets what was written, with the status it was written with. A panicking
// upgrade request is aborted instead.
//
// Middleware sees that 500 and not the panic, so access logs and metrics count
// it. An error reporter that catches panics itself belongs on the router.
//
// When the application stops, requests have half of its shutdown time to
// finish. The transport then cancels the contexts of those that still run, and
// closes their connections a second later, so that neither a stream nor a slow
// client can keep the application from closing its database.
//
// It can't wait for a handler that takes over its connection, as one for
// WebSockets does. It only cancels the context of that request, once the others
// are done. So the module has to close these connections in its own Stop, and
// wait there for the handlers to return: the database is still open then. Some
// WebSocket libraries hang up when their context ends. To say goodbye first,
// give them context.WithoutCancel(r.Context()).
type Config struct {
	Name       string
	Addr       string
	Server     *http.Server
	Middleware []Middleware
	// TLS makes the transport serve HTTPS, which includes HTTP/2. It needs a
	// certificate, in Certificates or from GetCertificate.
	TLS *tls.Config
	// Health configures the liveness and readiness endpoints.
	Health HealthConfig
	// MaxBodyBytes limits request bodies. Zero means 4 MiB and a negative
	// value means no limit. A request that declares a larger Content-Length
	// gets 413 before any handler runs; reading past the limit fails with
	// *http.MaxBytesError. The limit is for all routes: when one of them needs
	// more, raise it here and wrap the others in http.MaxBytesHandler.
	//
	// Go puts uploaded files that don't fit in memory, 32 MB by default, in
	// temporary files. The transport deletes them after the request, unless
	// middleware on the router passed on a copy of it, as r.WithContext makes.
	// Then the handler has to call r.MultipartForm.RemoveAll.
	MaxBodyBytes int64
}

// Transport owns one HTTP server runtime.
type Transport struct {
	config  Config
	adapter Adapter

	mu       sync.Mutex
	logger   *slog.Logger
	listener net.Listener // nil until Prepare succeeds
	server   *http.Server
	cancel   func() // cancels the contexts of the server's requests
	handlers atomic.Int64
	running  bool
	stopping atomic.Bool
	stopOnce sync.Once
	stopErr  error
}

// New creates an HTTP transport using adapter and config. Network resources are
// acquired by Prepare when the application starts.
func New(adapter Adapter, config Config) *Transport {
	config.Middleware = slices.Clone(config.Middleware)
	return &Transport{config: config, adapter: adapter}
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

// Prepare registers module routes, builds the handler chain, and binds the
// listener before any application runner starts.
func (t *Transport) Prepare(ctx context.Context, deps orda.TransportDeps) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.adapter == nil {
		return errors.New("http transport requires an adapter")
	}
	if deps.Health == nil {
		return errors.New("http transport requires a health evaluator")
	}
	if deps.Logger == nil {
		return errors.New("http transport requires a logger")
	}
	if t.config.TLS != nil {
		if t.config.Server != nil {
			return errors.New("http transport accepts Server or TLS, not both; set Server.TLSConfig instead")
		}
		if !hasCertificate(t.config.TLS) {
			return errors.New("http transport requires a certificate in TLS")
		}
	}
	health := t.config.Health.withDefaults()
	if err := health.validate(); err != nil {
		return err
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.listener != nil {
		return errors.New("http transport is already prepared")
	}
	if server := t.config.Server; server != nil {
		if other, ok := server.Handler.(transportHandler); ok && !other.transport.stopping.Load() {
			return errors.New("http transport requires a Server of its own: another transport already uses this one")
		}
	}

	// Panics are recovered on both sides of the middleware: inside, so that it
	// sees the 500, and outside, for its own.
	handler := recoverPanics(t.Name(), deps.Logger, removeUploads(t.adapter))
	for i, middleware := range slices.Backward(t.config.Middleware) {
		if middleware == nil {
			return fmt.Errorf("http middleware %d is nil", i)
		}
		handler = middleware(handler)
		if handler == nil {
			return fmt.Errorf("http middleware %d returned a nil handler", i)
		}
	}
	handler = limitBody(cmp.Or(t.config.MaxBodyBytes, defaultMaxBodyBytes), handler)
	handler = serveHealth(health, deps.Health, handler)
	handler = recoverPanics(t.Name(), deps.Logger, handler)
	handler = countHandlers(&t.handlers, handler)

	addr := cmp.Or(t.config.Addr, defaultAddr)
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on http addr %q: %w", addr, err)
	}
	defer func() {
		if t.listener == nil {
			_ = listener.Close()
		}
	}()

	if err := t.adapter.RegisterModules(deps.Modules); err != nil {
		return fmt.Errorf("register http modules: %w", err)
	}
	if err := checkHealthRoutes(t.adapter, health); err != nil {
		return err
	}

	server := t.config.Server
	if server == nil {
		server = &http.Server{
			TLSConfig:         t.config.TLS.Clone(), // Go 1.26 changes it
			ReadHeaderTimeout: defaultReadHeaderTimeout,
			ReadTimeout:       defaultReadTimeout,
			IdleTimeout:       defaultIdleTimeout,
			ErrorLog:          newErrorLog(t.Name(), deps.Logger),
		}
	}
	server.Addr = addr
	server.Handler = transportHandler{handler, t}

	t.logger = deps.Logger
	t.server = server
	t.cancel = cancellableRequests(server)
	t.listener = listener
	return nil
}

// hasCertificate reports whether config is meant for serving TLS. One without
// a certificate may come from http2.ConfigureServer, which also sets it on
// servers that don't use TLS.
func hasCertificate(config *tls.Config) bool {
	return config != nil && (len(config.Certificates) > 0 || config.GetCertificate != nil || config.GetConfigForClient != nil)
}

// Run serves HTTP or HTTPS until Stop is called or the server fails.
func (t *Transport) Run(context.Context) error {
	t.mu.Lock()
	server, listener, logger := t.server, t.listener, t.logger
	t.running = listener != nil
	t.mu.Unlock()
	if listener == nil {
		return errors.New("http transport is not prepared")
	}

	logger.Info("starting http server", "transport", t.Name(), "addr", listener.Addr().String())
	var err error
	if hasCertificate(server.TLSConfig) {
		err = server.ServeTLS(listener, "", "")
	} else {
		err = server.Serve(listener)
	}
	if t.stopping.Load() || errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return fmt.Errorf("http server: %w", err)
}

// Stop waits for the requests that are being served. Halfway to ctx's deadline,
// it cancels the contexts of those that still run, and a second later it closes
// their connections. It stops waiting for them when ctx ends. It is safe to call
// after Prepare even when Run never started.
func (t *Transport) Stop(ctx context.Context) error {
	if ctx == nil {
		return errors.New("http stop context is nil")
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
	cancelRequests := t.cancel
	t.mu.Unlock()
	if listener == nil {
		return nil
	}
	if !running {
		return closeListener(listener)
	}

	graceful := ctx
	if deadline, ok := ctx.Deadline(); ok {
		half := time.Until(deadline) / 2
		halfway := time.AfterFunc(half, func() {
			logger.Warn("http connections are still open, cancelling their requests", "transport", t.Name())
			cancelRequests()
		})
		defer halfway.Stop()
		var cancel func()
		graceful, cancel = context.WithTimeout(ctx, half+min(cutOffDelay, half/2))
		defer cancel()
	}
	// Shutdown doesn't wait for a handler that took over its connection, such
	// as a WebSocket's. This tells it to end.
	defer cancelRequests()
	err := server.Shutdown(graceful)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		// A handler that reads from or writes to a slow client doesn't notice that
		// its context has ended. It does notice a closed connection.
		logger.Warn("http connections are still open, closing them", "transport", t.Name())
		_ = server.Close()
		err = waitForHandlers(ctx, &t.handlers)
	}
	if err != nil {
		logger.Warn("http graceful shutdown failed, forcing close", "transport", t.Name(), "error", err)
		err = fmt.Errorf("gracefully stop http server: %w", err)
		if closeErr := server.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("force close http server: %w", closeErr))
		}
		return errors.Join(err, closeListener(listener))
	}
	logger.Info("http server stopped gracefully", "transport", t.Name())
	return closeListener(listener)
}

func closeListener(listener net.Listener) error {
	if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("close http listener: %w", err)
	}
	return nil
}

var _ orda.Transport = (*Transport)(nil)
