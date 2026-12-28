package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/gate"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// TestDefaultWireGitHubProjectTracker pins that a github-project or github
// primary config is wired as a zero-Dolt tracker through the assembly and is
// returned by Daemon.trackers without OpenTracker (which only knows bd and
// command adapters).
func TestDefaultWireGitHubProjectTracker(t *testing.T) {
	for _, kind := range []string{"github-project", "github"} {
		t.Run(kind, func(t *testing.T) {
			bin := t.TempDir()
			wrapper := filepath.Join(bin, "gh")
			if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { // #nosec G306 -- private test fixture
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

			cfg := &config.Config{Trackers: []config.Tracker{{
				Name:             "hq",
				Type:             kind,
				Path:             t.TempDir(),
				Owner:            "acme",
				ProjectNumber:    12,
				Repo:             "acme/widgets",
				StatusField:      "Workflow",
				StatusTodo:       "Backlog",
				StatusInProgress: "Doing",
				StatusInReview:   "Reviewing",
				StatusNeedsHuman: "Escalated",
				StatusDone:       "Shipped",
			}}}
			d, err := New(Options{
				Config:   cfg,
				StateDir: t.TempDir(),
				Machine:  "host",
				Actor:    "lambe@host",
				Wire:     DefaultWire(cfg, "", "lambe@host"),
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer d.cancel()

			trackers, err := d.trackers(t.Context())
			if err != nil {
				t.Fatalf("d.trackers: %v", err)
			}
			if len(trackers) != 1 {
				t.Fatalf("trackers = %v", trackers)
			}
			gh, ok := trackers[0].(*tracker.GitHubProject)
			if !ok {
				t.Fatalf("tracker = %T, want *tracker.GitHubProject", trackers[0])
			}
			got := gh.Config()
			if got.Owner != "acme" || got.ProjectNumber != 12 || got.Repo != "acme/widgets" ||
				got.StatusField != "Workflow" || got.StatusTodo != "Backlog" || got.StatusInProgress != "Doing" ||
				got.StatusInReview != "Reviewing" || got.StatusNeedsHuman != "Escalated" || got.StatusDone != "Shipped" ||
				got.Actor != "lambe@host" {
				t.Errorf("wired config = %+v", got)
			}
			if _, ok := d.asm.Gates.(*gate.Runner); !ok {
				t.Errorf("gates = %T, want *gate.Runner", d.asm.Gates)
			}
			if len(d.asm.Trackers) != 1 {
				t.Errorf("asm.Trackers = %v, want the github tracker", d.asm.Trackers)
			}
		})
	}
}
