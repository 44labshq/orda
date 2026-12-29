package orda

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"
)

// PanicError replaces a panic that orda recovered from application code it
// called, such as a lifecycle hook, runner or health check. orda logs the stack
// when it recovers the panic, then handles the PanicError like an error
// returned by that code. Panics in goroutines that application code starts
// itself cannot be recovered by orda.
type PanicError struct {
	// Value is the value passed to panic.
	Value any
	// Stack is the stack trace of the goroutine that panicked.
	Stack []byte
}

func (e *PanicError) Error() string {
	return fmt.Sprintf("panic: %v", e.Value)
}

// Unwrap returns Value when it is an error, so errors.Is and errors.As can
// match the original error.
func (e *PanicError) Unwrap() error {
	err, _ := e.Value.(error)
	return err
}

// newPanicError must be called from the deferred function that recovered
// value, so the stack still includes the panicking frames.
func newPanicError(value any) *PanicError {
	return &PanicError{Value: value, Stack: debug.Stack()}
}

// callSafely calls fn and returns a *PanicError if fn panics.
func callSafely(fn func() error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = newPanicError(recovered)
		}
	}()
	return fn()
}

// errHookRunning means that orda stopped waiting for a hook.
var errHookRunning = errors.New("still running after its context ended")

// errHookExited means that a hook ended its goroutine instead of returning.
var errHookExited = errors.New("called runtime.Goexit")

// call runs one hook of an application component and waits until it returns. A
// panic is logged with its stack and returned as a *PanicError, so callers
// handle it like any error returned by the hook. kind is the log key for the
// component: module, service or transport.
func (a *App) call(kind, name, hook string, fn func() error) error {
	return <-a.start(kind, name, hook, fn)
}

// callWithin is call for a hook that has to end. It returns errHookRunning if
// the hook is still running grace after the end of ctx.
func (a *App) callWithin(ctx context.Context, grace time.Duration, kind, name, hook string, fn func(context.Context) error) error {
	ended := a.start(kind, name, hook, func() error { return fn(ctx) })
	select {
	case err := <-ended:
		return err
	case <-ctx.Done():
	}
	select {
	case err := <-ended:
		return err
	case <-time.After(grace):
		return fmt.Errorf("%w: %w", errHookRunning, ctx.Err())
	}
}

// callClose is callWithin for a Close method.
func (a *App) callClose(ctx context.Context, kind, name string, closeFn func() error) error {
	return a.callWithin(ctx, stopGrace, kind, name, "Close", func(context.Context) error { return closeFn() })
}

// start runs a hook on its own goroutine, so that one that never returns, or
// calls runtime.Goexit, doesn't take the caller with it.
func (a *App) start(kind, name, hook string, fn func() error) <-chan error {
	ended := make(chan error, 1)
	go func() {
		err := errHookExited
		defer func() {
			if recovered := recover(); recovered != nil {
				panicErr := newPanicError(recovered)
				a.logger.Error("recovered panic", kind, name, "hook", hook, "error", panicErr, "stack", string(panicErr.Stack))
				err = panicErr
			}
			ended <- err
		}()
		err = fn()
	}()
	return ended
}
