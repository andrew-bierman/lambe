package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/overrides"
)

// cliAdapter is a task store with one open task, T-1. Its labels are the files
// in $1, and a write also adds the files in $2, as another client's write that
// lands between lambe's read and its own would.
const cliAdapter = `IFS= read -r request || exit 1
case "$request" in
*'"method":"dispatchable"'*)
  labels=
  for f in "$1"/*; do
    [ -e "$f" ] && labels="$labels${labels:+,}\"lambe:${f##*/}\""
  done
  printf '{"version":1,"result":[{"ID":"T-1","Title":"task","Status":"open","Labels":[%s]}]}\n' "$labels" ;;
*'"method":"add_workflow_label"'*)
  label=${request#*'"label":"lambe:'}
  : > "$1/${label%%'"'*}"
  for f in "$2"/*; do [ -e "$f" ] && : > "$1/${f##*/}"; done
  printf '{"version":1,"result":{}}\n' ;;
*) printf '{"version":1,"result":{}}\n' ;;
esac
`

type cliStore struct{ config, project, labels, racing string }

// newCLIStore configures workflows a and b on the adapter, without any
// completion gate, and an isolated user config directory.
func newCLIStore(t *testing.T) cliStore {
	t.Helper()
	dir := isolatedConfigDir(t)
	t.Setenv("LAMBE_STATE_DIR", t.TempDir())
	must(t, os.MkdirAll(filepath.Dir(overrides.UserPath()), 0o750))
	project := t.TempDir()
	s := cliStore{
		config: filepath.Join(dir, "lambe", "config.yaml"), project: project,
		labels: filepath.Join(project, "labels"), racing: filepath.Join(project, "racing"),
	}
	must(t, os.Mkdir(s.labels, 0o750))
	must(t, os.Mkdir(s.racing, 0o750))
	command, err := json.Marshal([]string{"/bin/sh", "-c", cliAdapter, "adapter", s.labels, s.racing})
	must(t, err)
	workflow := filepath.Join(project, "WORKFLOW.md")
	must(t, os.WriteFile(workflow, []byte("---\n---\nDo the task.\n"), 0o600))
	must(t, os.WriteFile(s.config, fmt.Appendf(nil, `harness: claude
trackers:
  - {name: local, type: command, path: %q, command: %s}
workflows:
  - {name: A, label: "lambe:a", path: %q}
  - {name: B, label: "lambe:b", path: %q}
`, project, command, workflow, workflow), 0o600))
	return s
}

func (s cliStore) writeGate(t *testing.T) {
	t.Helper()
	dir := filepath.Join(s.project, ".lambe", "formulas")
	must(t, os.MkdirAll(dir, 0o750))
	must(t, os.WriteFile(filepath.Join(dir, "g.formula.toml"), []byte("[gate]\ntype = \"shell\"\ncommand = \"true\"\n"), 0o600))
}

// Overrides can supply the completion gates and the harness of a workflow. The
// daemon runs such a setup, so enqueue must accept it and preview what will run.
func TestCLIEnqueueFollowsOverrides(t *testing.T) {
	s := newCLIStore(t)
	args := []string{"enqueue", "--config", s.config, "--workflow", "A", "T-1"}
	if code, _, stderr := cliExecute(args...); code != exitFailure || !strings.Contains(stderr, "no completion gate") {
		t.Fatalf("without any gate: code %d, stderr %q", code, stderr)
	}
	must(t, os.WriteFile(overrides.UserPath(), []byte(`roles:
  A:
    harness: agy
    model: fast
    gates: {checks: [{name: ok, type: shell, command: "true"}]}
`), 0o600))
	code, stdout, stderr := cliExecute(args...)
	if code != exitOK || !strings.Contains(stdout, "Harness: agy (fast)") || !strings.Contains(stdout, "overrides.yaml roles.A") {
		t.Errorf("code %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	// The override covers only workflow A.
	if code, _, _ := cliExecute("enqueue", "--config", s.config, "--workflow", "B", "T-1"); code != exitFailure {
		t.Errorf("workflow B has no gate, but enqueue exited %d", code)
	}

	// An override that points at a directory without gates outranks the
	// formulas, and the daemon refuses to run with it.
	s.writeGate(t)
	must(t, os.WriteFile(overrides.UserPath(), fmt.Appendf(nil, "global: {gates: {dir: %q}}\n", t.TempDir()), 0o600))
	if code, stdout, _ := cliExecute(args...); code != exitFailure {
		t.Errorf("an empty override gate directory was accepted: %q", stdout)
	}
}

// Two clients can both see an unlabelled task and add their own workflow. The
// daemon skips a task with two workflow labels, so the loser must not be told
// that it was queued.
func TestCLIEnqueueReportsALostRace(t *testing.T) {
	s := newCLIStore(t)
	s.writeGate(t)
	args := []string{"enqueue", "--config", s.config, "--workflow", "A", "--apply", "T-1"}
	must(t, os.WriteFile(filepath.Join(s.racing, "b"), nil, 0o600))
	code, stdout, stderr := cliExecute(args...)
	if code != exitFailure || stdout != "" || !strings.Contains(stderr, `"lambe:b"`) {
		t.Errorf("code %d, stdout %q, stderr %q; want a failure naming lambe:b", code, stdout, stderr)
	}
	must(t, os.Remove(filepath.Join(s.racing, "b")))
	must(t, os.Remove(filepath.Join(s.labels, "b")))
	must(t, os.Remove(filepath.Join(s.labels, "a")))
	if code, stdout, stderr := cliExecute(args...); code != exitOK || !strings.Contains(stdout, "Queued T-1") {
		t.Errorf("without a race: code %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

// doctor said "0 completion gate(s)" next to ok when the gates came from an
// override or a workflow's gate_dir.
func TestCLIDoctorCountsOverrideGates(t *testing.T) {
	s := newCLIStore(t)
	must(t, os.WriteFile(overrides.UserPath(), []byte(`global: {gates: {checks: [{type: shell, command: "true"}, {type: shell, command: "true"}]}}`), 0o600))
	_, stdout, _ := cliExecute("doctor", "--config", s.config, "--json")
	var results []checkResult
	must(t, json.Unmarshal([]byte(stdout), &results))
	for _, r := range results {
		if r.Name == "gates" {
			if r.Status != statusOK || r.Detail != "A: 2 completion gate(s); B: 2 completion gate(s)" {
				t.Errorf("gates = %+v", r)
			}
			return
		}
	}
	t.Errorf("no gates check in %s", stdout)
}
