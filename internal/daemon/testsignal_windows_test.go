//go:build !unix

package daemon

import (
	"syscall"
	"testing"
)

func requirePOSIXSignals(t *testing.T) {
	t.Helper()
	t.Skip("POSIX self-signaling is not supported on this platform")
}

func sendSelfSignal(t *testing.T, _ syscall.Signal) {
	t.Helper()
	t.Fatal("POSIX self-signaling is not supported on this platform")
}
