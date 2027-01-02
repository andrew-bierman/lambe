// Package contain keeps a panic in one unit of work from ending the process.
//
// Use it only around work whose state is dropped or rebuilt after a failure,
// such as one task's worker. State shared with the rest of the daemon cannot be
// trusted after a panic, so code that owns it should still crash.
package contain

import (
	"fmt"
	"log/slog"
	"runtime/debug"
)

// PanicError is the error for a contained panic.
type PanicError struct {
	// Value is what was passed to panic.
	Value any
}

// Error implements error.
func (e *PanicError) Error() string { return fmt.Sprintf("panic: %v", e.Value) }

// Unwrap returns the panic value when it is an error.
func (e *PanicError) Unwrap() error {
	err, _ := e.Value.(error)
	return err
}

// Do runs fn. If fn panics, Do logs the panic with its stack under the name
// what and returns a *PanicError. It cannot stop fatal runtime errors, such as
// concurrent map writes, or panics in goroutines that fn starts.
func Do(log *slog.Logger, what string, fn func()) (err error) {
	defer func() {
		if value := recover(); value != nil {
			err = &PanicError{Value: value}
			log.Error("panic contained; the daemon continues", "in", what, "error", err, "stack", string(debug.Stack()))
		}
	}()
	fn()
	return nil
}
