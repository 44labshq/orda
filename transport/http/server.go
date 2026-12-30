package ordahttp

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"github.com/44labshq/orda"
)

// recoverPanics logs a panic from next with its stack and answers 500.
//
// It does not wrap the ResponseWriter, so handlers keep http.Flusher,
// http.Hijacker and the other optional interfaces. In exchange it cannot tell
// whether the handler had started its response: if it had, net/http ignores
// the 500 and the client keeps what was written. An upgrade request is
// aborted instead, because its handler may have hijacked the connection.
// A panic with http.ErrAbortHandler, which aborts a response on purpose,
// passes through without being logged.
func recoverPanics(transport string, logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			recovered := recover()
			if recovered == nil {
				return
			}
			if recovered == http.ErrAbortHandler {
				panic(recovered)
			}
			panicErr := &orda.PanicError{Value: recovered, Stack: debug.Stack()}
			logger.Error("recovered panic",
				"transport", transport,
				"method", r.Method,
				"path", r.URL.Path,
				"error", panicErr,
				"stack", string(panicErr.Stack),
			)
			if isUpgrade(r) {
				// net/http closes the connection unless the handler took it.
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(http.StatusInternalServerError)
		}()
		next.ServeHTTP(w, r)
	})
}

// isUpgrade reports whether r asks to switch protocols, as a WebSocket
// handshake does. Some clients offer HTTP/2 that way with every request, which
// net/http ignores.
func isUpgrade(r *http.Request) bool {
	if strings.EqualFold(r.Header.Get("Upgrade"), "h2c") {
		return false
	}
	for _, value := range r.Header.Values("Connection") {
		for token := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

// limitBody caps request bodies at limit bytes; a negative limit disables the
// cap. A request that declares a larger Content-Length is rejected with 413
// before next runs, and reading past the limit fails with *http.MaxBytesError.
func limitBody(limit int64, next http.Handler) http.Handler {
	if limit < 0 {
		return next
	}
	limited := http.MaxBytesHandler(next, limit)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > limit {
			lingerAfterReply(w, r)
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		limited.ServeHTTP(w, r)
	})
}

// removeUploads deletes the temporary files of a multipart form once next has
// returned. net/http deletes only those of the request it created, and limitBody
// passes on a copy, as most middleware does.
func removeUploads(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if r.MultipartForm != nil {
				_ = r.MultipartForm.RemoveAll()
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// lingerAfterReply makes net/http wait before it closes the connection of a
// client that's still sending its body, because closing at once can destroy the
// answer before the client reads it. net/http does so for a body that passed the
// limit of a MaxBytesReader. HTTP/2 doesn't need it, and a client that sent
// Expect: 100-continue isn't sending: reading would ask it to start.
func lingerAfterReply(w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor == 1 && r.Header.Get("Expect") == "" {
		_, _ = http.MaxBytesReader(w, r.Body, 0).Read(make([]byte, 1))
	}
}

// errStopping is the cause of a request's context that Stop cancelled.
var errStopping = errors.New("http transport is stopping")

// cancellableRequests returns a function that cancels the contexts of all the
// requests that server serves. They still derive from the server's own
// BaseContext, if it has one.
func cancellableRequests(server *http.Server) func() {
	requests, cancel := context.WithCancelCause(context.Background())
	base := server.BaseContext
	server.BaseContext = func(listener net.Listener) context.Context {
		if base == nil {
			return requests
		}
		ctx, cancel := context.WithCancelCause(base(listener))
		context.AfterFunc(requests, func() { cancel(errStopping) })
		return ctx
	}
	return func() { cancel(errStopping) }
}

// transportHandler is the handler of a Server that transport uses. A second
// transport would replace it, and with it the first one's middleware.
type transportHandler struct {
	http.Handler
	transport *Transport
}

// countHandlers counts the requests that next is handling in running. It leaves
// out upgrade requests, because their handlers may take over the connection, and
// then Stop doesn't wait for them.
func countHandlers(running *atomic.Int64, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isUpgrade(r) {
			running.Add(1)
			defer running.Add(-1)
		}
		next.ServeHTTP(w, r)
	})
}

// waitForHandlers returns once no handler is running, or when ctx ends.
func waitForHandlers(ctx context.Context, running *atomic.Int64) error {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for running.Load() > 0 {
		select {
		case <-tick.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// newErrorLog routes net/http's own error messages, such as failed accepts
// and superfluous WriteHeader calls, to the application logger.
func newErrorLog(transport string, logger *slog.Logger) *log.Logger {
	return log.New(errorLogWriter{transport: transport, logger: logger}, "", 0)
}

type errorLogWriter struct {
	transport string
	logger    *slog.Logger
}

func (w errorLogWriter) Write(message []byte) (int, error) {
	w.logger.Warn("http server error", "transport", w.transport, "error", strings.TrimSpace(string(message)))
	return len(message), nil
}
