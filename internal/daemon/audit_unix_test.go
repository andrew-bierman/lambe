//go:build unix

package daemon

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A terminating signal that arrives behind queued reloads must stop a
// multiplexed daemon. The first reload is held open by reading a FIFO, so the
// signals pile up the way they do behind a slow one.
//
// Signals are process-wide, so this test stays serial.
func TestMuxTerminatingSignalSurvivesPendingReloads(t *testing.T) {
	rig := newMuxRig(t, 2, nil)
	path := filepath.Join(t.TempDir(), "lambe.yaml")
	rig.opts.ConfigPath = path
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := NewMux(rig.opts)
	if err != nil {
		t.Fatal(err)
	}
	done := runMux(t, m, rig)
	rig.waitStates(t, idle)
	send := func(sig syscall.Signal) {
		t.Helper()
		if err := syscall.Kill(os.Getpid(), sig); err != nil {
			t.Fatal(err)
		}
	}
	send(syscall.SIGHUP)
	fifo, err := os.OpenFile(path, os.O_WRONLY, 0) // #nosec G304 -- temp dir; returns once the reload reads it
	if err != nil {
		t.Fatal(err)
	}
	send(syscall.SIGHUP)
	// Signals sent together are delivered in no promised order; let the reload
	// request be queued first.
	time.Sleep(200 * time.Millisecond)
	send(syscall.SIGTERM)
	time.Sleep(200 * time.Millisecond)

	// Later reloads read a regular file.
	regular := path + ".new"
	rig.writeConfig(t, regular, "")
	if err := os.Rename(regular, path); err != nil {
		t.Fatal(err)
	}
	if _, err := fifo.WriteString(rig.configYAML("")); err != nil {
		t.Fatal(err)
	}
	_ = fifo.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v", err)
		}
	case <-time.After(slowMachine):
		t.Fatal("SIGTERM was lost behind pending reloads")
	}
}
