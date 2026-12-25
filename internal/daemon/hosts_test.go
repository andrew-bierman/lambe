package daemon

import (
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/remote"
)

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
