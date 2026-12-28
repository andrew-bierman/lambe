package config

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestGitHubProjectTrackerDefaultsAndAlias(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"github-project", "github"} {
		t.Run(kind, func(t *testing.T) {
			file := writeTemp(t, `
trackers:
  - name: hq
    type: `+kind+`
`)
			cfg, err := Load(Options{File: file})
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if len(cfg.Trackers) != 1 {
				t.Fatalf("trackers = %+v", cfg.Trackers)
			}
			tr := cfg.Trackers[0]
			if tr.Name != "hq" || tr.Type != kind || tr.Path != filepath.Dir(file) {
				t.Errorf("identity/path = %+v", tr)
			}
			if tr.Owner != "andrew-bierman" || tr.ProjectNumber != 5 || tr.Repo != "andrew-bierman/lambe" {
				t.Errorf("project defaults = owner %q number %d repo %q", tr.Owner, tr.ProjectNumber, tr.Repo)
			}
			if tr.StatusField != "Status" || tr.StatusTodo != "Todo" || tr.StatusInProgress != "In Progress" ||
				tr.StatusInReview != "In Review" || tr.StatusNeedsHuman != "Needs Human" || tr.StatusDone != "Done" {
				t.Errorf("status defaults = %+v", tr)
			}
			wantStatuses := map[string]string{
				"todo":        "Todo",
				"in_progress": "In Progress",
				"in_review":   "In Review",
				"needs_human": "Needs Human",
				"done":        "Done",
			}
			if !reflect.DeepEqual(tr.Statuses, wantStatuses) {
				t.Errorf("statuses map = %+v", tr.Statuses)
			}
		})
	}
}

func TestGitHubProjectTrackerExplicitConfig(t *testing.T) {
	t.Parallel()
	file := writeTemp(t, `
trackers:
  - name: hq
    type: github-project
    owner: acme
    project: 12
    repo: acme/widgets
    status_field: Workflow
    status_todo: Backlog
    status_in_progress: Doing
    status_in_review: Reviewing
    status_needs_human: Escalated
    status_done: Shipped
`)
	cfg, err := Load(Options{File: file})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	tr := cfg.Trackers[0]
	if tr.Owner != "acme" || tr.ProjectNumber != 12 || tr.Repo != "acme/widgets" {
		t.Errorf("project override = owner %q number %d repo %q", tr.Owner, tr.ProjectNumber, tr.Repo)
	}
	if tr.StatusField != "Workflow" || tr.StatusTodo != "Backlog" || tr.StatusInProgress != "Doing" ||
		tr.StatusInReview != "Reviewing" || tr.StatusNeedsHuman != "Escalated" || tr.StatusDone != "Shipped" {
		t.Errorf("status overrides = %+v", tr)
	}
	if tr.Statuses["todo"] != "Backlog" || tr.Statuses["done"] != "Shipped" || tr.Statuses["needs_human"] != "Escalated" {
		t.Errorf("statuses = %+v", tr.Statuses)
	}
	if tr.FormulasDir() == "" {
		t.Errorf("formula dir should still resolve for the gate runner")
	}

	// project_number is accepted as the primary spelling.
	file = writeTemp(t, `
trackers:
  - name: hq
    type: github-project
    project_number: 9
`)
	cfg, err = Load(Options{File: file})
	if err != nil {
		t.Fatalf("Load project_number: %v", err)
	}
	if got := cfg.Trackers[0].ProjectNumber; got != 9 {
		t.Errorf("project_number = %d, want 9", got)
	}
}

func TestGitHubProjectTrackerInvalidConfig(t *testing.T) {
	t.Parallel()
	// A github tracker cannot carry the command adapter's fields.
	file := writeTemp(t, `
trackers:
  - name: hq
    type: github-project
    formula_dir: rules
`)
	if _, err := Load(Options{File: file}); err == nil || !strings.Contains(err.Error(), "formula_dir require type command") {
		t.Errorf("formula_dir error = %v", err)
	}

	file = writeTemp(t, `
trackers:
  - name: hq
    type: github
    command: [./adapter]
`)
	if _, err := Load(Options{File: file}); err == nil || !strings.Contains(err.Error(), "command and formula_dir require type command") {
		t.Errorf("command error = %v", err)
	}

	file = writeTemp(t, `
trackers:
  - name: hq
    type: github-project
    project_number: banana
`)
	if _, err := Load(Options{File: file}); err == nil || !strings.Contains(err.Error(), "trackers[0].project_number must be a positive integer") {
		t.Errorf("non-integer project error = %v", err)
	}

	file = writeTemp(t, `
trackers:
  - name: hq
    type: github-project
    project_number: 0
`)
	if _, err := Load(Options{File: file}); err == nil || !strings.Contains(err.Error(), "project_number must be a positive integer") {
		t.Errorf("explicit project_number=0 error = %v", err)
	}

	file = writeTemp(t, `
trackers:
  - name: hq
    type: github-project
    project_number: -3
`)
	if _, err := Load(Options{File: file}); err == nil || !strings.Contains(err.Error(), "project_number must be a positive integer") {
		t.Errorf("negative project error = %v", err)
	}
}
