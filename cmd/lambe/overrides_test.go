package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/config"
)

func TestRunOverrideFlags(t *testing.T) {
	dir := t.TempDir()
	workflow, file := filepath.Join(dir, "WORKFLOW.md"), filepath.Join(dir, "lambe.yaml")
	for path, content := range map[string]string{workflow: "x", file: "harness: pi\n"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, _, err := parseRunConfig([]string{"--config", file, "--harness-override", "claude", "--override", "hooks.before_run=make", "--max-turns-override=4", workflow})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"harness=claude", "hooks.before_run=make", "max_turns=4"}; !reflect.DeepEqual(cfg.Overrides, want) {
		t.Fatalf("overrides = %q, want %q", cfg.Overrides, want)
	}
	for _, args := range [][]string{
		{"--override", "nope=1"},
		{"--max-turns-override", "zero"},
		{"--symphony", "--harness-override", "claude"},
	} {
		_, _, err := parseRunConfig(append([]string{"--config", file}, args...))
		var usage usageError
		if !errors.As(err, &usage) {
			t.Errorf("%v: error %v, want a usage error", args, err)
		}
	}
}

func TestDoctorReportsOverrides(t *testing.T) {
	home, repo := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	cfg := &config.Config{Harness: "pi", Trackers: []config.Tracker{{Name: "a", Type: "repo", Path: repo}}}
	if r := checkOverrides(cfg); r.Status != statusSkip {
		t.Fatalf("no files: %+v", r)
	}
	local := filepath.Join(repo, ".lambe.local.yaml")
	if err := os.WriteFile(local, []byte("harness: nope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := checkOverrides(cfg); r.Status != statusFail || !strings.Contains(r.Detail, `unknown harness "nope"`) {
		t.Fatalf("bad harness: %+v", r)
	}
}
