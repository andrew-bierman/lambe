package daemon

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/remote"
	"github.com/andrew-bierman/lambe/internal/tracker"
	"github.com/andrew-bierman/lambe/internal/worker/sshtest"
)

// Two stores of one daemon use the same issue id on the same worker host.
// The host's single slot is shared, their workspaces are not, and the store
// that waits is not left to its idle poll.
func TestMuxStoresShareWorkerHosts(t *testing.T) {
	srv := sshtest.Install(t, "")
	rig := newMuxRig(t, 2, func(cfg *config.Config) {
		cfg.Hosts = []config.Host{{
			Name: "nuc", Transport: remote.KindSSH, Target: "nuc", Worker: true,
			WorkspaceRoot: "~/ws", MaxConcurrent: 1,
		}}
		cfg.Worker = config.Worker{ProbeInterval: time.Minute, ProbeTimeout: 10 * time.Second}
	})
	for _, store := range rig.stores {
		store.add("same")
	}
	rig.start(t)
	eventually(t, 60*time.Second, func() bool {
		for _, store := range rig.stores {
			if store.issue("same").Status != tracker.StatusClosed {
				return false
			}
		}
		return true
	})
	rig.runner.mu.Lock()
	defer rig.runner.mu.Unlock()
	if rig.runner.peak != 1 || len(rig.runner.workspaces) != 2 {
		t.Fatalf("peak %d in workspaces %v, want one run at a time in two workspaces", rig.runner.peak, rig.runner.workspaces)
	}
	root, err := filepath.EvalSymlinks(srv.Home)
	if err != nil {
		t.Fatal(err)
	}
	for dir := range rig.runner.workspaces {
		if !strings.HasPrefix(dir, filepath.Join(root, "ws")+"/") {
			t.Fatalf("workspace %s is not on the worker host", dir)
		}
	}
}

func TestCheckHarnessWithWorkerHosts(t *testing.T) {
	t.Parallel()
	worker := []config.Host{{Name: "box", Transport: remote.KindSSH, Target: "box", Worker: true}}
	missing := []string{"lambe-no-such-agent"}
	for _, tc := range []struct {
		name  string
		local bool
		hosts []config.Host
		ok    bool
	}{
		{"runs here and there", true, worker, false},
		{"runs only on worker hosts", false, worker, true},
		{"no worker hosts", false, nil, false},
	} {
		cfg := &config.Config{Harness: "acp", ACP: config.ACP{Command: missing}, Hosts: tc.hosts, Worker: config.Worker{Local: tc.local}}
		if err := CheckHarness(cfg); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok = %v", tc.name, err, tc.ok)
		}
	}
}

func TestHostsChanged(t *testing.T) {
	t.Parallel()
	base := func() *config.Config {
		return &config.Config{
			Capabilities: []string{"linux"}, Worker: config.Worker{Local: true},
			Hosts: []config.Host{{Name: "box", Worker: true}, {Name: "viewer"}},
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*config.Config)
		want   bool
	}{
		{"nothing", func(*config.Config) {}, false},
		{"a host only lambe global uses", func(c *config.Config) { c.Hosts[1].Lambe = "/opt/lambe" }, false},
		{"a worker host", func(c *config.Config) { c.Hosts[0].MaxConcurrent = 3 }, true},
		{"capabilities", func(c *config.Config) { c.Capabilities = nil }, true},
		{"worker settings", func(c *config.Config) { c.Worker.OfflineGrace = time.Minute }, true},
	} {
		updated := base()
		tc.change(updated)
		if got := hostsChanged(base(), updated); got != tc.want {
			t.Errorf("%s: hostsChanged = %v, want %v", tc.name, got, tc.want)
		}
	}
}
