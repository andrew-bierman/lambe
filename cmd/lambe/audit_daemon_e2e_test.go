package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
)

// A second `lambe run` whose config reaches the served store through a symlink
// must exit 3 like any other second instance. Both daemons would claim under
// one actor, which trackers treat as the same owner, so nothing downstream
// would stop them from running a task twice. A killed daemon frees both names.
func TestE2ESymlinkedStoreIsServedOnce(t *testing.T) {
	t.Parallel()
	rig := newSupervisionRig(t, "test -f done.txt", "LAMBE_FAKE_QUIET=0s")
	link := filepath.Join(rig.root, "link")
	must(t, os.Symlink(rig.repo, link))
	body, err := os.ReadFile(rig.cfg)
	must(t, err)
	aliasCfg := filepath.Join(rig.root, "alias.yaml")
	must(t, os.WriteFile(aliasCfg, []byte(strings.ReplaceAll(string(body), rig.repo, link)), 0o600)) // #nosec G703 -- temp dir

	first := rig.start("first")
	rig.waitFor(120*time.Second, 100*time.Millisecond, "the first daemon to run", func() bool {
		return strings.Contains(rig.logText(), "lambe daemon running")
	})

	log, err := os.Create(filepath.Join(rig.root, "alias.log"))
	must(t, err)
	defer func() { _ = log.Close() }()
	second := exec.Command(lambeBin, "run", "-config", aliasCfg) // #nosec G204 -- binary built by this test
	second.Dir, second.Env = rig.root, rig.env
	second.Stdout, second.Stderr = log, log
	proc.PrepareGroup(second)
	must(t, second.Start())
	exited := make(chan error, 1)
	go func() { exited <- second.Wait() }()
	select {
	case err := <-exited:
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 3 {
			t.Fatalf("second daemon: %v, want exit code 3\n%s", err, rig.logText())
		}
	case <-time.After(30 * time.Second):
		_ = proc.Kill(second.Process.Pid, syscall.SIGKILL)
		t.Fatalf("a second daemon kept running on the same store until killed: %v", <-exited)
	}

	// SIGKILL leaves the lock files behind but not the locks.
	must(t, first.Process.Kill())
	_ = first.Wait()
	rig.cfg = aliasCfg
	replacement := rig.start("replacement")
	rig.waitFor(120*time.Second, 100*time.Millisecond, "a daemon to replace the killed one", func() bool {
		out, _ := os.ReadFile(filepath.Join(rig.root, "replacement.log")) // #nosec G304 -- temp dir
		return strings.Contains(string(out), "lambe daemon running")
	})
	stopDaemon(t, replacement)
}
