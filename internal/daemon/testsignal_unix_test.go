//go:build unix

package daemon

import (
	"os"
	"syscall"
	"testing"
)

func requirePOSIXSignals(_ *testing.T) {}

func sendSelfSignal(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), sig); err != nil {
		t.Fatalf("send %v: %v", sig, err)
	}
}
