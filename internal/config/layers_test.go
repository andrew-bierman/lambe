package config

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// A key or section without a value, and a blank environment variable, set
// nothing: the layer below stays in force.
func TestUnsetValuesKeepTheLayerBelow(t *testing.T) {
	const twoStores = "trackers:\n  - {name: a, type: repo, path: /a}\n  - {name: b, type: repo, path: /b}\n"
	for name, tc := range map[string]struct {
		file string
		env  []string
		ok   func(*Config) bool
	}{
		"empty section":         {file: "supervisor:\n  # tick_seconds: 5\nharness: codex\n", ok: func(c *Config) bool { return c.Harness == "codex" && c.Supervisor.TickSeconds == defaultTickSeconds }},
		"key without a value":   {file: "worker:\n  local:\nsupervisor:\n  orphan_claim_ttl:\n", ok: func(c *Config) bool { return c.Worker.Local && c.Supervisor.OrphanClaimTTL == time.Hour }},
		"blank env boolean":     {file: "stateapi:\n  enable: true\n", env: []string{"LAMBE_STATEAPI_ENABLE="}, ok: func(c *Config) bool { return c.StateAPI.Enable }},
		"blank env integer":     {file: "supervisor:\n  tick_seconds: 5\n", env: []string{"LAMBE_SUPERVISOR_TICK_SECONDS="}, ok: func(c *Config) bool { return c.Supervisor.TickSeconds == 5 }},
		"env names a section":   {file: "multiplex:\n  enable: true\n" + twoStores, env: []string{"LAMBE_MULTIPLEX=1"}, ok: (*Config).Multiplexed},
		"blank env string":      {file: "git:\n  name: Bot\n", env: []string{"LAMBE_GIT_NAME="}, ok: func(c *Config) bool { return c.Git.Name == "" }},
		"padded env integer":    {env: []string{"LAMBE_SUPERVISOR_TICK_SECONDS= 5 "}, ok: func(c *Config) bool { return c.Supervisor.TickSeconds == 5 }},
		"padded file boolean":   {file: "rex:\n  enable: \" true \"\n", ok: func(c *Config) bool { return c.RexEnabled }},
		"padded file duration":  {file: "supervisor:\n  stall_after: \"2m \"\n", ok: func(c *Config) bool { return c.Supervisor.StallAfter == 2*time.Minute }},
		"zero without a suffix": {file: "supervisor:\n  orphan_claim_ttl: 0\n", ok: func(c *Config) bool { return c.Supervisor.OrphanClaimTTL == 0 }},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := Load(Options{File: writeConfig(t, tc.file), Env: append([]string{}, tc.env...)})
			if err != nil {
				t.Fatal(err)
			}
			if !tc.ok(cfg) {
				t.Errorf("setting lost: %+v", cfg)
			}
		})
	}
}

// Each of these used to load, with the setting silently ignored or misread.
func TestLoadRejectsValuesItWouldIgnore(t *testing.T) {
	for name, tc := range map[string]struct{ file, want string }{
		"duration without a unit": {"supervisor:\n  silence_timeout: 30\n", "supervisor.silence_timeout: expected a duration"},
		"dotted key":              {"supervisor.tick_seconds: 5\n", `"tick_seconds" nested under "supervisor"`},
		"trackers not a list":     {"trackers: here\n", "trackers must be a YAML list"},
		"tracker not a mapping":   {"trackers:\n  - here\n  - {name: a, type: repo, path: .}\n", "trackers must be a YAML list"},
		"list for a string":       {"workflow_path: [a]\n", "workflow_path: expected a string"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Load(Options{File: writeConfig(t, tc.file), Env: []string{}})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

// `lambe --config <(generate)` hands over a pipe, which can be read only once.
func TestLoadReadsAPipeOnce(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if _, err := w.WriteString("supervisor:\n  tick_seconds: 77\n"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(Options{File: fmt.Sprintf("/dev/fd/%d", r.Fd()), Env: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Supervisor.TickSeconds != 77 {
		t.Fatalf("tick_seconds = %d, want 77", cfg.Supervisor.TickSeconds)
	}
}
