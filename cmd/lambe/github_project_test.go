package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/httpstate"
)

// writeCLIFakeGH installs a fake gh that fails GraphQL and serves a fixed
// GitHub Project item list through the item-list fallback. It lets CLI tests
// exercise github-project configs without a live network or any .beads store.
func writeCLIFakeGH(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	body := "Active claim\n\n<!-- lambe:metadata -->\n{\"lambe_owner\":\"lambe@host\"}\n<!-- /lambe:metadata -->\n"
	items := map[string]any{"items": []map[string]any{
		{
			"id": "PVTI_cli_206", "status": "In progress", "title": "Open task", "url": "https://github.com/andrew-bierman/lambe/issues/206",
			"labels": []string{"lambe:claimed", "lambe:in-progress"}, "assignees": []string{},
			"content": map[string]any{
				"__typename": "Issue", "type": "Issue", "number": 206, "title": "Open task", "body": body,
				"state": "OPEN", "url": "https://github.com/andrew-bierman/lambe/issues/206",
				"repository": "andrew-bierman/lambe", "createdAt": "2026-01-13T01:02:03Z", "updatedAt": "2026-01-13T01:02:03Z",
			},
		},
	}}
	encoded, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	itemsPath := filepath.Join(dir, "items.json")
	if err := os.WriteFile(itemsPath, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
case "$1 $2" in
  "api graphql") echo "no graphql in offline test" >&2; exit 1 ;;
  "project item-list") cat '` + itemsPath + `' ;;
  "project field-list") echo '{"fields":[]}' ;;
  "project item-edit"|"project item-add"|"issue edit"|"issue comment"|"issue close"|"issue create") exit 0 ;;
  *) echo "unexpected fake gh: $*" >&2; exit 2 ;;
esac
`
	gh := filepath.Join(dir, "gh")
	if err := os.WriteFile(gh, []byte(script), 0o700); err != nil { // #nosec G306 -- private test fixture executable
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// githubProjectCLIFixture writes a complete zero-Beads github-project config
// with a workflow and gates outside .beads, and returns its config path.
func githubProjectCLIFixture(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "gates"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "gates", "g.formula.toml"), []byte("[gate]\ntype = \"shell\"\ncommand = \"exit 0\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	workflow := filepath.Join(repo, "WORKFLOW.md")
	if err := os.WriteFile(workflow, []byte("---\nagent:\n  max_concurrent_agents: 2\n---\nWork {{ issue }}"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(repo, "config.yaml")
	yaml := `harness: acp
acp:
  command: ["sh"]
workflow_path: ` + workflow + `
workflows:
  - name: general
    label: lambe:general
    path: ` + workflow + `
    gate_dir: ` + filepath.Join(repo, "gates") + `
trackers:
  - name: hq
    type: github-project
    path: ` + repo + `
    owner: andrew-bierman
    project_number: 5
    repo: andrew-bierman/lambe
`
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfgPath
}

func TestGitHubProjectCLIWorksWithoutBeads(t *testing.T) {
	writeCLIFakeGH(t)
	cfgPath := githubProjectCLIFixture(t)
	t.Setenv("LAMBE_CONFIG", "")

	// requireLocalTracker must accept both GitHub aliases and still reject a
	// plain repo tracker with no .beads directory.
	missingBeads := t.TempDir()
	for _, tc := range []struct {
		kind string
		want bool
	}{
		{"github-project", true}, {"github", true}, {"command", true}, {"repo", false}, {"hub", false},
	} {
		cfg := &config.Config{Trackers: []config.Tracker{{Name: "hq", Type: tc.kind, Path: missingBeads}}}
		err := requireLocalTracker(cfg)
		if tc.want && err != nil {
			t.Errorf("requireLocalTracker(%s) = %v, want nil", tc.kind, err)
		}
		if !tc.want && (err == nil || !strings.Contains(err.Error(), ".beads")) {
			t.Errorf("requireLocalTracker(%s) = %v, want .beads error", tc.kind, err)
		}
	}

	// CLI status reads the fake project and never asks for .beads.
	code, out, errs := run(t, "status", "--config", cfgPath)
	if code != 0 || !strings.Contains(out, "andrew-bierman/lambe#206") {
		t.Fatalf("status code=%d stderr=%q stdout:\n%s", code, errs, out)
	}

	// queue --json carries per-status counts from the tracker read.
	code, out, errs = run(t, "queue", "--json", "--config", cfgPath)
	if code != 0 {
		t.Fatalf("queue code=%d stderr=%q stdout:\n%s", code, errs, out)
	}
	var queueResp httpstate.QueueResponse
	if err := json.Unmarshal([]byte(out), &queueResp); err != nil {
		t.Fatalf("decode queue: %v\n%s", err, out)
	}
	if queueResp.StatusCounts["In progress"] != 1 {
		t.Fatalf("queue status_counts = %+v, want In progress=1", queueResp.StatusCounts)
	}

	// Claims and doctor resolve through OpenTracker/init without Dolt or Beads.
	code, _, errs = run(t, "claims", "list", "--config", cfgPath)
	if code != 0 || strings.Contains(errs, ".beads") {
		t.Fatalf("claims list code=%d stderr=%q", code, errs)
	}
	code, out, errs = run(t, "doctor", "--json", "--config", cfgPath)
	if code != 0 {
		t.Fatalf("doctor code=%d stderr=%q stdout:\n%s", code, errs, out)
	}
	var report []checkResult
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode doctor report: %v\n%s", err, out)
	}
	got := statuses(report)
	if got["tracker"] != statusOK {
		t.Errorf("doctor tracker = %q, want ok (all: %v)", got["tracker"], got)
	}
	if got["bd"] != "" {
		t.Errorf("doctor ran a bd check for github-project config: %v", got)
	}

	// runDaemonWithContext must get past requireLocalTracker and daemon.New
	// with no .beads; a short deadline stops the supervisor tick loop.
	isolatedConfigDir(t)
	t.Setenv("LAMBE_CONFIG", "")
	t.Setenv("LAMBE_STATE_DIR", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := runDaemonWithContext(ctx, []string{"--config", cfgPath}); err != nil {
		if strings.Contains(err.Error(), ".beads") {
			t.Fatalf("run still demanded .beads: %v", err)
		}
		t.Fatalf("run with github-project config: %v", err)
	}
}
