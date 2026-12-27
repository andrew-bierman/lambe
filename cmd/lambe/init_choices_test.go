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
	"github.com/andrew-bierman/lambe/internal/overrides"
)

func TestInitChoosesDetectedACPAgent(t *testing.T) {
	isolatedConfigDir(t)
	project := t.TempDir()
	t.Chdir(project)
	mustNil(t, os.Mkdir(".beads", 0o750))
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	mustNil(t, os.WriteFile(filepath.Join(bin, "gemini"), []byte("#!/bin/sh\nexit 99\n"), 0o700)) // #nosec G306 -- test stub needs the executable bit.

	var out bytes.Buffer
	mustNil(t, runInit(nil, strings.NewReader("\n\n"), &out))
	cfg, err := config.Load(config.Options{File: config.DefaultPath(), Env: []string{}})
	mustNil(t, err)
	if cfg.Harness != "acp" || cfg.ACP.Agent != "gemini" {
		t.Errorf("selected harness = %q, ACP = %+v", cfg.Harness, cfg.ACP)
	}
	if !strings.Contains(out.String(), "Detected agent harnesses: gemini") {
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

// stubPATH replaces PATH with a directory holding the named executables.
func stubPATH(t *testing.T, names ...string) {
	t.Helper()
	bin := t.TempDir()
	for _, name := range names {
		mustNil(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 99\n"), 0o700)) // #nosec G306 -- test stub needs the executable bit.
	}
	t.Setenv("PATH", bin)
}

func TestInitDetectsEveryHarness(t *testing.T) {
	for _, tc := range []struct {
		installed []string
		detected  string
		harness   string
	}{
		{[]string{"claude"}, "claude", "claude"},
		{[]string{"agy"}, "agy", "agy"},
		{[]string{"opencode"}, "opencode", "opencode"},
		{[]string{"agy", "claude"}, "claude, agy", "claude"},
		{[]string{"agy", "claude", "codex", "codex-acp", "pi"}, "pi, codex, codex-app-server, claude, agy", "pi"},
	} {
		t.Run(strings.Join(tc.installed, "+"), func(t *testing.T) {
			isolatedConfigDir(t)
			t.Chdir(t.TempDir())
			mustNil(t, os.Mkdir(".beads", 0o750))
			stubPATH(t, append(tc.installed, "bd")...)
			var out bytes.Buffer
			mustNil(t, runInit(nil, strings.NewReader("\n\n"), &out))
			cfg, err := config.Load(config.Options{File: config.DefaultPath(), Env: []string{}})
			mustNil(t, err)
			if cfg.Harness != tc.harness || !strings.Contains(out.String(), "Detected agent harnesses: "+tc.detected+"\n") {
				t.Errorf("harness = %q, want %q; output:\n%s", cfg.Harness, tc.harness, out.String())
			}
			if strings.Contains(out.String(), "not found") {
				t.Errorf("install hint for an installed executable:\n%s", out.String())
			}
		})
	}
}

func TestInitPrintsInstallCommands(t *testing.T) {
	const missing = " was not found on PATH"
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"pi", nil, []string{"npm install -g @earendil-works/pi-coding-agent   # pi" + missing}},
		{"claude", []string{"--harness", "claude"}, []string{"https://claude.ai/install.sh | bash   # claude" + missing}},
		{"agy", []string{"--harness", "agy"}, []string{"https://antigravity.google/cli/install.sh | bash   # agy" + missing}},
		{"opencode", []string{"--harness", "opencode"}, []string{"npm install -g opencode-ai   # opencode" + missing}},
		{"codex", []string{"--harness", "codex"}, []string{"npm install -g @agentclientprotocol/codex-acp   # codex-acp" + missing}},
		{"app-server", []string{"--harness", "codex-app-server"}, []string{"npm install -g @openai/codex   # codex" + missing}},
		{"acp agent", []string{"--acp-agent", "gemini"}, []string{"npm install -g @google/gemini-cli   # gemini" + missing}},
		{"beads", nil, []string{"gastownhall/beads/main/scripts/install.sh | bash   # bd" + missing}},
		{"adapters", []string{"--acp-command", `["my-agent"]`, "--tracker-command", `["my-tracker"]`}, []string{"my-agent was not found; install it or correct acp.command", "my-tracker was not found; create the adapter", "docs/TASK-STORE-ADAPTERS.md"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolatedConfigDir(t)
			t.Chdir(t.TempDir())
			stubPATH(t)
			var out bytes.Buffer
			mustNil(t, runInit(append(tc.args, "--non-interactive"), strings.NewReader(""), &out))
			_, steps, _ := strings.Cut(out.String(), "next steps:")
			for _, want := range tc.want {
				if !strings.Contains(steps, want) {
					t.Errorf("next steps lack %q:\n%s", want, steps)
				}
			}
		})
	}
}

func TestEveryInitHarnessHasAnInstallCommand(t *testing.T) {
	for _, name := range initHarnessNames() {
		if harnessInstalls[name] == "" {
			t.Errorf("no install command for %s", name)
		}
	}
}

func TestInitWritesStarterOverridesOnlyOnRequest(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		args        []string
		want        bool
	}{
		{"declined by default", "\n\n\n", nil, false},
		{"accepted", "\n\ny\n", nil, true},
		{"flag", "", []string{"--non-interactive", "--harness", "claude", "--overrides"}, true},
		{"non-interactive", "", []string{"--non-interactive"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := isolatedConfigDir(t)
			t.Chdir(t.TempDir())
			mustNil(t, os.Mkdir(".beads", 0o750))
			stubPATH(t, "claude", "agy", "bd")
			mustNil(t, runInit(tc.args, strings.NewReader(tc.input), &bytes.Buffer{}))
			path := filepath.Join(dir, "lambe", overrides.UserFileName)
			content, err := os.ReadFile(path) // #nosec G304 -- test directory
			if !tc.want {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("overrides.yaml written without a request: %v", err)
				}
				return
			}
			mustNil(t, err)
			// As written it changes nothing; uncommented it is valid.
			set, err := overrides.Load(overrides.Options{UserPath: path})
			mustNil(t, err)
			if s, _ := overrides.Merge(set.Layers().Stack(overrides.Target{Dir: "/x/my-repo"})); s.Harness != nil {
				t.Errorf("the starter file changes settings: %+v", s)
			}
			_, body, _ := strings.Cut(string(content), "# global:")
			uncommented := strings.ReplaceAll("\n# global:"+body, "\n# ", "\n")
			live, err := overrides.ParseFile([]byte(uncommented), dir, nil)
			mustNil(t, err)
			if chain := live.Global.Chain(); len(chain) != 2 || chain[0].Name != "claude" || chain[1].Name != "agy" {
				t.Errorf("suggested chain = %v, want the detected harnesses", chain)
			}
		})
	}
}

func TestInitKeepsExistingOverrides(t *testing.T) {
	dir := isolatedConfigDir(t)
	t.Chdir(t.TempDir())
	path := filepath.Join(dir, "lambe", overrides.UserFileName)
	mustNil(t, os.MkdirAll(filepath.Dir(path), 0o750))
	mustNil(t, os.WriteFile(path, []byte("global: {harness: agy}\n"), 0o600))
	var out bytes.Buffer
	mustNil(t, runInit([]string{"--non-interactive", "--overrides"}, strings.NewReader(""), &out))
	content, err := os.ReadFile(path) // #nosec G304 -- test directory
	mustNil(t, err)
	if string(content) != "global: {harness: agy}\n" || !strings.Contains(out.String(), "kept existing "+path) {
		t.Errorf("existing overrides replaced: %q\n%s", content, out.String())
	}
}
