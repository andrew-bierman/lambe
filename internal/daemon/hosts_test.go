package daemon

import (
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/overrides"
	"github.com/andrew-bierman/lambe/internal/remote"
	"github.com/andrew-bierman/lambe/internal/symphony"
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

// With worker.local: false nothing runs here, so no route, stage or failover
// check may require the agent on this machine. An unknown harness still fails.
func TestRunChecksWithRemoteOnlyWorkers(t *testing.T) {
	t.Parallel()
	cfg := overrideConfig(t.TempDir())
	cfg.HarnessProfiles["remote"] = config.HarnessProfile{Driver: "claude", Command: []string{"lambe-no-such-agent"}}
	cfg.Harness = "remote"
	cfg.Hosts = []config.Host{{Name: "box", Transport: remote.KindSSH, Target: "box", Worker: true}}
	writeText(t, cfg.WorkflowPath, "---\nstages: [{id: a}, {id: b, harness: remote}]\n---\nx")
	plans, err := PlanRuns(cfg, overrides.Layers{})
	if err != nil {
		t.Fatal(err)
	}
	for _, local := range []bool{false, true} {
		cfg.Worker.Local = local
		if err := CheckRuns(cfg, plans, nil); (err != nil) != local {
			t.Errorf("worker.local %v: CheckRuns = %v", local, err)
		}
		if err := newHarnessRunner("remote", cfg).HarnessAvailable(symphony.HarnessChoice{Name: "remote"}); (err != nil) != local {
			t.Errorf("worker.local %v: HarnessAvailable = %v", local, err)
		}
	}
	cfg.Worker.Local = false
	if err := newHarnessRunner("remote", cfg).HarnessAvailable(symphony.HarnessChoice{Name: "no-such-harness"}); err == nil {
		t.Error("an unknown harness must stay unavailable")
	}
}

// A workflow named on the command line outlives a reload, like the override
// flags do; one from the config file follows the file.
func TestMuxReloadKeepsTheCommandLineWorkflow(t *testing.T) {
	t.Parallel()
	for _, fromFlag := range []bool{true, false} {
		root := t.TempDir()
		file := filepath.Join(root, "config.yaml")
		text := "multiplex: {enable: true}\ntrackers:\n"
		for _, name := range []string{"a", "b"} {
			writeText(t, filepath.Join(root, name, "WORKFLOW.md"), "own")
			text += "  - {name: " + name + ", type: repo, path: " + filepath.Join(root, name) + "}\n"
		}
		writeText(t, file, text+"workflow_path: "+filepath.Join(root, "old.md")+"\n")
		cfg, err := config.Load(config.Options{File: file})
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(root, "new.md")
		if fromFlag {
			want = filepath.Join(root, "flag.md")
			cfg.UseWorkflow(want)
		}
		m, err := NewMux(MuxOptions{
			Options:   Options{Config: cfg, ConfigPath: file, StateDir: filepath.Join(root, "state"), Log: slog.New(slog.DiscardHandler)},
			WireStore: func(*config.Config) func(*Assembly) error { return nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		writeText(t, file, text+"workflow_path: "+filepath.Join(root, "new.md")+"\n")
		for range 2 { // the second reload starts from a reloaded configuration
			m.reload()
			for _, s := range m.stores {
				if got := s.config().WorkflowPath; got != want {
					t.Errorf("from flag %v: store %s uses %s after a reload, want %s", fromFlag, s.name, got, want)
				}
			}
		}
	}
}
