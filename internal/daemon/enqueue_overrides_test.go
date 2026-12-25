package daemon

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/overrides"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// TestEnqueueAPIFollowsOverrideGates queues a task through the state API when an
// override file, not the configured directory, decides the completion gates.
func TestEnqueueAPIFollowsOverrideGates(t *testing.T) {
	t.Parallel()
	const gateFile = "[gate]\ntype = \"shell\"\ncommand = \"exit 0\"\n"
	for _, tc := range []struct {
		name       string
		configured bool // the workflow's own gate directory holds a gate
		override   string
		want       error
	}{
		{"override supplies the only gate", false, `global: {gates: {checks: [{type: shell, command: "true"}]}}`, nil},
		{"override points at an empty directory", true, fmt.Sprintf("global: {gates: {dir: %q}}", t.TempDir()), httpstate.ErrEnqueueInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo, gates, user := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "overrides.yaml")
			files := map[string]string{filepath.Join(repo, "WORKFLOW.md"): "Work {{ issue }}", user: tc.override}
			if tc.configured {
				files[filepath.Join(gates, "g.formula.toml")] = gateFile
			}
			for path, content := range files {
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			set, err := overrides.Load(overrides.Options{UserPath: user})
			if err != nil {
				t.Fatal(err)
			}
			cfg := stateAPIConfig(repo, true)
			cfg.Workflows = []config.NamedWorkflow{{Name: "Repo tasks", Label: "lambe:repo", GateDir: gates, Path: filepath.Join(repo, "WORKFLOW.md")}}
			tr := &enqueueTestTracker{fakeTracker: newFakeTracker()}
			tr.issues["enq-1"] = tracker.Issue{ID: "enq-1", Title: "Test", Status: tracker.StatusOpen}
			d := &Daemon{log: slog.New(slog.DiscardHandler), runCtx: t.Context(), primary: tr, opts: Options{Config: cfg, StateDir: t.TempDir(), Overrides: set}}
			d.cfg.Store(cfg)
			if _, err := d.enqueue(t.Context(), httpstate.EnqueueRequest{Issue: "enq-1", Workflow: "Repo tasks"}, ""); !errors.Is(err, tc.want) {
				t.Errorf("enqueue preview = %v, want %v", err, tc.want)
			}
		})
	}
}
