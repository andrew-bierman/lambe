package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
)

func TestWakeCommandRequestsImmediateCycle(t *testing.T) {
	d, err := New(Options{Config: &config.Config{}, StateDir: t.TempDir(), Machine: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.cancel)
	ticked := make(chan struct{}, 1)
	d.loop = contextTicker(func(context.Context) error {
		ticked <- struct{}{}
		return nil
	})
	done := make(chan struct{})
	dir := t.TempDir()
	go func() {
		defer close(done)
		d.watchWakeCommand(d.runCtx, dir, []string{"/bin/sh", "-c", "exit 0"})
	}()
	select {
	case <-ticked:
	case <-time.After(3 * time.Second):
		t.Error("notification did not trigger a dispatch cycle")
	}
	d.cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Error("notification loop did not stop")
	}
}

func TestTaskChangeDuringRefreshSchedulesAnotherScan(t *testing.T) {
	d, err := New(Options{Config: &config.Config{}, StateDir: t.TempDir(), Machine: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.cancel)
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	d.loop = contextTicker(func(ctx context.Context) error {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	})
	d.poke()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("first scan did not start")
	}
	d.scheduleDispatch()
	close(release)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("task change was lost during the first scan")
	}
}
