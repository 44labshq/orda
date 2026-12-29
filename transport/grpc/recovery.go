package ordagrpc

import (
	"context"
	"log/slog"
	"runtime/debug"
	"slices"

	"github.com/44labshq/orda"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// defaultMaxConcurrentStreams bounds the streams one client connection can
// keep open at once. grpc-go's own default is unlimited.
const defaultMaxConcurrentStreams = 1000

// serverOptions returns the options of the server that the transport builds.
// The caller's come after the limit, so that they can override it. Panics are
// recovered on both sides of the caller's interceptors: inside, so that those
// see an error, and outside, for their own. The recovery is chained, so it
// never conflicts with an interceptor that the caller installs.
func serverOptions(transport string, logger *slog.Logger, callers []grpc.ServerOption) []grpc.ServerOption {
	logger = logger.With("transport", transport)
	recovery := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(UnaryRecovery(logger)),
		grpc.ChainStreamInterceptor(StreamRecovery(logger)),
	}
	limit := []grpc.ServerOption{grpc.MaxConcurrentStreams(defaultMaxConcurrentStreams)}
	return slices.Concat(recovery, limit, callers, recovery)
}

// UnaryRecovery returns an interceptor that recovers a panic in a unary RPC
// handler. It logs the panic to logger with its stack, and sends the client
// codes.Internal without the panic value. The server the transport builds
// uses it; add it to a Config.Server you build yourself, after the interceptors
// that should see that error instead of the panic:
//
//	grpc.NewServer(grpc.ChainUnaryInterceptor(ordagrpc.UnaryRecovery(logger)))
func UnaryRecovery(logger *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (response any, err error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				err = recoveredPanic(logger, info.FullMethod, recovered)
			}
		}()
		return handler(ctx, request)
	}
}

// StreamRecovery is UnaryRecovery for streaming RPCs:
//
//	grpc.NewServer(grpc.ChainStreamInterceptor(ordagrpc.StreamRecovery(logger)))
func StreamRecovery(logger *slog.Logger) grpc.StreamServerInterceptor {
	return func(server any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				err = recoveredPanic(logger, info.FullMethod, recovered)
			}
		}()
		return handler(server, stream)
	}
}

// recoveredPanic logs a panic recovered from an RPC handler and returns the
// status sent to the client, which never includes the panic value. It must be
// called from the deferred function that recovered the panic, so the stack
// still includes the panicking frames.
func recoveredPanic(logger *slog.Logger, method string, recovered any) error {
	panicErr := &orda.PanicError{Value: recovered, Stack: debug.Stack()}
	logger.Error("recovered panic",
		"method", method,
		"error", panicErr,
		"stack", string(panicErr.Stack),
	)
	return status.Error(codes.Internal, "internal error")
}
