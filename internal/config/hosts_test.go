package config

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/remote"
)

func TestHostsLoad(t *testing.T) {
	cfg, err := Load(Options{File: writeTemp(t, `
capabilities: [linux]
hosts:
  - name: mini
    transport: ssh
    target: me@mini.local
    capabilities: [macos, xcode]
    worker: true
    workspace_root: ~/work
    max_concurrent: 3
    max_load: 1.5
    env: ["PATH=/opt/bin:/usr/bin:/bin"]
  - name: studio
    transport: rex
    state_dirs: [/srv/lambe]
worker:
  local_max_concurrent: 2
  offline_grace: 5m
`), Env: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	want := []Host{
		{Name: "mini", Transport: remote.KindSSH, Target: "me@mini.local", Capabilities: []string{"macos", "xcode"}, Lambe: "lambe", Worker: true, WorkspaceRoot: "~/work", MaxConcurrent: 3, MaxLoad: 1.5, Env: []string{"PATH=/opt/bin:/usr/bin:/bin"}},
		{Name: "studio", Transport: remote.KindRex, Target: "studio", StateDirs: []string{"/srv/lambe"}, Lambe: "lambe", MaxConcurrent: 1},
	}
	if !reflect.DeepEqual(cfg.Hosts, want) {
		t.Fatalf("hosts = %+v", cfg.Hosts)
	}
	if got := cfg.WorkerHosts(); len(got) != 1 || got[0].Name != "mini" {
		t.Fatalf("worker hosts = %+v", got)
	}
	if want := (Worker{Local: true, LocalMaxConcurrent: 2, OfflineGrace: 5 * time.Minute, ProbeInterval: 30 * time.Second, ProbeTimeout: 10 * time.Second}); cfg.Worker != want {
		t.Fatalf("worker = %+v", cfg.Worker)
	}
}

func TestHostsValidation(t *testing.T) {
	for _, tc := range []struct{ name, config, want string }{
		{"not a list", `hosts: mini`, "YAML list"},
		{"missing name", `hosts: [{transport: ssh}]`, ".name"},
		{"unknown key", `hosts: [{name: a, transport: ssh, capabilites: [x]}]`, "did you mean"}, //nolint:misspell // the typo is the test
		{"duplicate", `hosts: [{name: a, transport: ssh}, {name: a, transport: ssh}]`, "duplicate host"},
		{"self", "machine: a\nhosts: [{name: a, transport: ssh}]", "is this machine"},
		{"transport", `hosts: [{name: a, transport: telnet}]`, "ssh or rex"},
		{"option target", `hosts: [{name: a, transport: ssh, target: -oProxyCommand=id}]`, "invalid remote target"},
		{"rex worker", `hosts: [{name: a, transport: rex, worker: true}]`, "need transport ssh"},
		{"worker-only key", `hosts: [{name: a, transport: ssh, max_concurrent: 2}]`, "requires worker: true"},
		{"root", `hosts: [{name: a, transport: ssh, worker: true, workspace_root: "~/"}]`, "workspace_root"},
		{"relative root", `hosts: [{name: a, transport: ssh, worker: true, workspace_root: work}]`, "workspace_root"},
		{"dotdot root", `hosts: [{name: a, transport: ssh, worker: true, workspace_root: "~/../x"}]`, "workspace_root"},
		{"env", `hosts: [{name: a, transport: ssh, worker: true, env: ["A;id=x"]}]`, "env[0]"},
		{"concurrency", `hosts: [{name: a, transport: ssh, worker: true, max_concurrent: 0}]`, "max_concurrent"},
		{"capability", `capabilities: ["a b"]`, "capability"},
		{"nowhere to run", `worker: {local: false}`, "at least one host"},
		{"probe", `worker: {probe_interval: 0s}`, "probe_interval"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(Options{File: writeTemp(t, tc.config), Env: []string{}})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}
