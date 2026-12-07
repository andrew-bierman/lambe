package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/config"
)

func TestInitChoosesDetectedACPAgent(t *testing.T) {
	isolatedConfigDir(t)
	project := t.TempDir()
	t.Chdir(project)
	mustNil(t, os.Mkdir(".beads", 0o750))
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	mustNil(t, os.WriteFile(filepath.Join(bin, "opencode"), []byte("#!/bin/sh\nexit 99\n"), 0o700)) // #nosec G306 -- test stub needs the executable bit.

	var out bytes.Buffer
	mustNil(t, runInit(nil, strings.NewReader("\n\n"), &out))
	cfg, err := config.Load(config.Options{File: config.DefaultPath(), Env: []string{}})
	mustNil(t, err)
	if cfg.Harness != "acp" || cfg.ACP.Agent != "opencode" {
		t.Errorf("selected harness = %q, ACP = %+v", cfg.Harness, cfg.ACP)
	}
	if !strings.Contains(out.String(), "Detected agent harnesses: opencode") {
		t.Errorf("setup did not display the detected harness:\n%s", out.String())
	}
}

func TestInitConfiguresCommandTrackerWithoutBeads(t *testing.T) {
	const acpArgv = `["./bin/custom agent","argument with spaces"]`
	const trackerArgv = `["./bin/custom tracker","--project","project with spaces"]`
	for _, tc := range []struct {
		name  string
		input string
		args  []string
	}{
		{"interactive", "custom\n" + acpArgv + "\ncommand\n" + trackerArgv + "\n", nil},
		{"noninteractive", "", []string{"--non-interactive", "--acp-command", acpArgv, "--tracker-command", trackerArgv}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolatedConfigDir(t)
			project := t.TempDir()
			t.Chdir(project)
			cwd, err := os.Getwd()
			mustNil(t, err)
			t.Setenv("PATH", t.TempDir())
			t.Setenv("LAMBE_CONFIG", filepath.Join(t.TempDir(), "lambe.yaml"))
			var out bytes.Buffer
			mustNil(t, runInit(tc.args, strings.NewReader(tc.input), &out))

			cfg, err := config.Load(config.Options{File: os.Getenv("LAMBE_CONFIG"), Env: []string{}})
			mustNil(t, err)
			if cfg.Harness != "acp" || !slices.Equal(cfg.ACP.Command, []string{filepath.Join(cwd, "bin", "custom agent"), "argument with spaces"}) {
				t.Errorf("harness = %q, ACP = %+v", cfg.Harness, cfg.ACP)
			}
			if len(cfg.Trackers) != 1 || cfg.Trackers[0].Type != "command" || !slices.Equal(cfg.Trackers[0].Command, []string{filepath.Join(cwd, "bin", "custom tracker"), "--project", "project with spaces"}) {
				t.Errorf("trackers = %+v", cfg.Trackers)
			}
			_, err = os.Stat(".beads")
			if !errors.Is(err, os.ErrNotExist) {
				t.Errorf(".beads must not be created, stat error = %v", err)
			}
			_, err = os.Stat(filepath.Join(".lambe", "formulas", "keep-tests-green.formula.toml"))
			mustNil(t, err)
			if strings.Contains(out.String(), "bd init") || strings.Contains(out.String(), "bd create") {
				t.Errorf("Beads instructions for command adapter:\n%s", out.String())
			}
		})
	}
}

func TestInitRejectsInvalidArgvBeforeWriting(t *testing.T) {
	for _, argv := range []string{`"not an array"`, `[]`, `[""]`, `["adapter",null]`, `["adapter","\u0000"]`} {
		t.Run(argv, func(t *testing.T) {
			isolatedConfigDir(t)
			t.Chdir(t.TempDir())
			path := filepath.Join(t.TempDir(), "lambe.yaml")
			err := runInit([]string{"--config", path, "--non-interactive", "--tracker-command", argv}, strings.NewReader(""), &bytes.Buffer{})
			var usage usageError
			if !errors.As(err, &usage) {
				t.Errorf("expected usage error, got %v", err)
			}
			for _, candidate := range []string{path, "WORKFLOW.md", ".lambe", ".beads"} {
				if _, err := os.Stat(candidate); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("invalid command must leave %s absent, stat error = %v", candidate, err)
				}
			}
		})
	}
}
