// SPDX-License-Identifier: GPL-3.0-or-later

package config_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/config"
)

func TestBuiltinPresetsTable(t *testing.T) {
	presets := config.BuiltinPresets()
	if len(presets) == 0 {
		t.Fatal("BuiltinPresets returned empty slice")
	}

	wantOrder := []string{"pi", "codex", "acp", "codex-app-server", "claude", "agy", "opencode", "grok", "amp", "kiro"}
	if got := config.BuiltinHarnessNames(); !slices.Equal(got, wantOrder) {
		t.Fatalf("BuiltinHarnessNames() = %v, want %v", got, wantOrder)
	}

	for _, p := range presets {
		t.Run(p.Name, func(t *testing.T) {
			got, ok := config.LookupPreset(p.Name)
			if !ok {
				t.Fatalf("LookupPreset(%q) = false", p.Name)
			}
			if got.Driver != p.Driver {
				t.Fatalf("Driver = %q, want %q", got.Driver, p.Driver)
			}
			if !slices.Equal(got.Command, p.Command) {
				t.Fatalf("Command = %v, want %v", got.Command, p.Command)
			}

			cmd, hasCmd := config.PresetCommand(p.Name)
			if p.Name == "acp" {
				if hasCmd || cmd != nil {
					t.Fatalf("acp PresetCommand = %v, %v; want nil, false", cmd, hasCmd)
				}
			} else {
				if !hasCmd || !slices.Equal(cmd, p.Command) {
					t.Fatalf("PresetCommand(%q) = %v, %v; want %v, true", p.Name, cmd, hasCmd, p.Command)
				}
				// Verify returned slice is a defensive copy.
				cmd[0] = "mutated"
				cmd2, _ := config.PresetCommand(p.Name)
				if cmd2[0] == "mutated" {
					t.Fatalf("PresetCommand(%q) shared backing slice", p.Name)
				}
			}

			cfg := &config.Config{Harness: p.Name}
			if !cfg.HasHarness(p.Name) {
				t.Fatalf("HasHarness(%q) = false", p.Name)
			}
			prof := cfg.Profile(p.Name)
			if prof.Driver != p.Name {
				t.Fatalf("Profile(%q).Driver = %q, want %q", p.Name, prof.Driver, p.Name)
			}
		})
	}
}

func TestConfigAcceptsEveryBuiltinHarnessAndProfile(t *testing.T) {
	for _, name := range config.BuiltinHarnessNames() {
		t.Run(name, func(t *testing.T) {
			yaml := "harness: " + name + "\n"
			if name != "acp" {
				yaml += "harnesses:\n  - name: custom-" + name + "\n    driver: " + name + "\n    command: [" + name + ", --custom]\n    env: [FOO=bar]\n"
			}
			cfgPath := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(config.Options{File: cfgPath, Env: []string{}})
			if err != nil {
				t.Fatalf("config.Load(%q) failed: %v", name, err)
			}
			if cfg.Harness != name {
				t.Fatalf("cfg.Harness = %q, want %q", cfg.Harness, name)
			}
			if name != "acp" {
				prof := cfg.Profile("custom-" + name)
				if prof.Driver != name || !slices.Equal(prof.Command, []string{name, "--custom"}) || !slices.Equal(prof.Env, []string{"FOO=bar"}) {
					t.Fatalf("custom profile = %+v", prof)
				}
			}
		})
	}

	badPath := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(badPath, []byte("harness: nonexistent\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(config.Options{File: badPath, Env: []string{}}); err == nil || !strings.Contains(err.Error(), "opencode") {
		t.Fatalf("unknown harness error = %v, want list including opencode", err)
	}
}
