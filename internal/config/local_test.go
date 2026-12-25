package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeLayers writes config.yaml and, when local is non-empty,
// config.local.yaml into a fresh directory and returns the base path.
func writeLayers(t *testing.T, base, local string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(base), 0o600); err != nil {
		t.Fatal(err)
	}
	if local != "" {
		if err := os.WriteFile(filepath.Join(dir, "config.local.yaml"), []byte(local), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestLocalPath(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"config.yaml":                  "config.local.yaml",
		"/home/u/.config/lambe/c.yaml": "/home/u/.config/lambe/c.local.yaml",
		"/p/.lambe/config.yaml":        "/p/.lambe/config.local.yaml",
		"/p/config.yml":                "/p/config.local.yml",
		"/p/config":                    "/p/config.local",
		"/p/.config":                   "/p/.config.local",
		"WORKFLOW.md":                  "WORKFLOW.local.md",
	} {
		if got := LocalPath(in); got != want {
			t.Errorf("LocalPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// defaults < config.yaml < config.local.yaml < LAMBE_* env < flags.
func TestLocalConfigPrecedence(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		base, local string
		env         []string
		flags       map[string]string
		want        int
	}{
		"default only":            {want: defaultTickSeconds},
		"file beats default":      {base: "supervisor:\n  tick_seconds: 5\n", want: 5},
		"local beats default":     {local: "supervisor:\n  tick_seconds: 6\n", want: 6},
		"local beats file":        {base: "supervisor:\n  tick_seconds: 5\n", local: "supervisor:\n  tick_seconds: 6\n", want: 6},
		"env beats local":         {base: "supervisor:\n  tick_seconds: 5\n", local: "supervisor:\n  tick_seconds: 6\n", env: []string{"LAMBE_SUPERVISOR_TICK_SECONDS=7"}, want: 7},
		"flag beats env":          {local: "supervisor:\n  tick_seconds: 6\n", env: []string{"LAMBE_SUPERVISOR_TICK_SECONDS=7"}, flags: map[string]string{"supervisor.tick_seconds": "8"}, want: 8},
		"blank local keeps file":  {base: "supervisor:\n  tick_seconds: 5\n", local: "supervisor:\n  tick_seconds:\n", want: 5},
		"empty local keeps file":  {base: "supervisor:\n  tick_seconds: 5\n", local: "# nothing yet\n", want: 5},
		"blank env keeps local":   {local: "supervisor:\n  tick_seconds: 6\n", env: []string{"LAMBE_SUPERVISOR_TICK_SECONDS="}, want: 6},
		"padded local is trimmed": {local: "supervisor:\n  tick_seconds: \" 9 \"\n", want: 9},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg, err := Load(Options{File: writeLayers(t, tc.base, tc.local), Env: append([]string{}, tc.env...), Flags: tc.flags})
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Supervisor.TickSeconds != tc.want {
				t.Errorf("tick_seconds = %d, want %d", cfg.Supervisor.TickSeconds, tc.want)
			}
		})
	}
}

func TestLocalConfigMergesSectionsKeyByKey(t *testing.T) {
	t.Parallel()
	path := writeLayers(t,
		"harness: codex\nsupervisor:\n  tick_seconds: 5\n  silence_timeout: 3m\ngit:\n  name: Team Bot\n  email: bot@example.com\n",
		"harness: claude\nsupervisor:\n  attempt_cap: 3\ngit:\n  name: Me\n",
	)
	cfg, err := Load(Options{File: path, Env: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Harness != "claude" {
		t.Errorf("harness = %q, want claude", cfg.Harness)
	}
	if cfg.Supervisor.TickSeconds != 5 || cfg.Supervisor.SilenceTimeout != 3*time.Minute || cfg.Supervisor.AttemptCap != 3 {
		t.Errorf("supervisor = %+v, want base keys kept and attempt_cap from local", cfg.Supervisor)
	}
	if cfg.Git.Name != "Me" || cfg.Git.Email != "bot@example.com" {
		t.Errorf("git = %+v, want name from local and email from base", cfg.Git)
	}
	if want := filepath.Join(filepath.Dir(path), "config.local.yaml"); cfg.LocalFile != want {
		t.Errorf("LocalFile = %q, want %q", cfg.LocalFile, want)
	}
}

func TestLocalConfigReplacesListsWhole(t *testing.T) {
	t.Parallel()
	path := writeLayers(t,
		"trackers:\n  - {name: shared, type: repo, path: /shared}\n  - {name: other, type: repo, path: /other}\nlabels: [team, lambe]\n",
		"trackers:\n  - {name: mine, type: repo, path: checkout}\nlabels: [mine]\n",
	)
	cfg, err := Load(Options{File: path, Env: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Trackers) != 1 || cfg.Trackers[0].Name != "mine" {
		t.Fatalf("trackers = %+v, want only the local tracker", cfg.Trackers)
	}
	if len(cfg.Labels) != 1 || cfg.Labels[0] != "mine" {
		t.Errorf("labels = %v, want [mine]", cfg.Labels)
	}
}

func TestLocalConfigAbsentLeavesLoadUnchanged(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{File: writeLayers(t, "harness: codex\n", ""), Env: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Harness != "codex" || cfg.LocalFile != "" {
		t.Errorf("harness=%q LocalFile=%q, want codex and no local file", cfg.Harness, cfg.LocalFile)
	}
}

func TestLocalConfigIsValidatedLikeTheFile(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ local, want string }{
		"unknown key":       {"supervisr:\n  tick_seconds: 5\n", "config.local.yaml"},
		"misspelled key":    {"supervisor:\n  tick_secnds: 5\n", "tick_seconds"},
		"dotted key":        {"supervisor.tick_seconds: 5\n", `"tick_seconds" nested under "supervisor"`},
		"wrong type":        {"supervisor:\n  silence_timeout: 30\n", "expected a duration"},
		"invalid yaml":      {"supervisor: [\n", "config.local.yaml"},
		"invalid harness":   {"harness: nope\n", "nope"},
		"bad list item key": {"trackers:\n  - {name: a, type: repo, path: /a, pth: x}\n", "trackers[0].pth"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := Load(Options{File: writeLayers(t, "harness: pi\n", tc.local), Env: []string{}})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestLocalConfigMustBePrivateRegularFile(t *testing.T) {
	t.Parallel()
	t.Run("group-writable", func(t *testing.T) {
		t.Parallel()
		path := writeLayers(t, "harness: pi\n", "harness: claude\n")
		if err := os.Chmod(LocalPath(path), 0o664); err != nil { //nolint:gosec // G302: the test needs an insecure mode
			t.Fatal(err)
		}
		_, err := Load(Options{File: path, Env: []string{}})
		if err == nil || !strings.Contains(err.Error(), "group/world-writable") {
			t.Fatalf("err = %v, want a permissions error", err)
		}
	})
	t.Run("symlink", func(t *testing.T) {
		t.Parallel()
		path := writeLayers(t, "harness: pi\n", "")
		target := filepath.Join(filepath.Dir(path), "real.yaml")
		if err := os.WriteFile(target, []byte("harness: claude\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, LocalPath(path)); err != nil {
			t.Fatal(err)
		}
		_, err := Load(Options{File: path, Env: []string{}})
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("err = %v, want a not-regular-file error", err)
		}
	})
	t.Run("directory", func(t *testing.T) {
		t.Parallel()
		path := writeLayers(t, "harness: pi\n", "")
		if err := os.Mkdir(LocalPath(path), 0o700); err != nil {
			t.Fatal(err)
		}
		_, err := Load(Options{File: path, Env: []string{}})
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("err = %v, want a not-regular-file error", err)
		}
	})
}

// Relative paths in the local file resolve against the config directory, the
// same as in config.yaml beside it.
func TestLocalConfigRelativePathsResolveAgainstConfigDir(t *testing.T) {
	t.Parallel()
	path := writeLayers(t, "harness: pi\n", "workspace:\n  root: work\n")
	cfg, err := Load(Options{File: path, Env: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(filepath.Dir(path), "work"); cfg.WorkspaceRoot != want {
		t.Errorf("workspace root = %q, want %q", cfg.WorkspaceRoot, want)
	}
}

func TestLocalConfigOversized(t *testing.T) {
	t.Parallel()
	path := writeLayers(t, "harness: pi\n", "")
	if err := os.WriteFile(LocalPath(path), make([]byte, MaxConfigBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(Options{File: path, Env: []string{}})
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("err = %v, want an oversized-file error", err)
	}
}
