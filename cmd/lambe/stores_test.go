package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

// writeStoresConfig writes a config with one tracker directory per name and
// makes it the default for the test.
func writeStoresConfig(t *testing.T, multiplex bool, extra string, names ...string) (root string) {
	t.Helper()
	isolatedConfigDir(t)
	root = t.TempDir()
	t.Chdir(root)
	t.Setenv("LAMBE_STATE_DIR", filepath.Join(root, "state"))
	var b strings.Builder
	fmt.Fprintf(&b, "harness: acp\nacp:\n  command: [sh]\nmachine: box\nmultiplex:\n  enable: %t\n%strackers:\n", multiplex, extra)
	for _, name := range names {
		dir := filepath.Join(root, name)
		must(t, os.MkdirAll(dir, 0o750))
		fmt.Fprintf(&b, "  - {name: %s, type: repo, path: %q}\n", name, dir)
	}
	path := filepath.Join(root, "lambe.yaml")
	must(t, os.WriteFile(path, []byte(b.String()), 0o600))
	t.Setenv("LAMBE_CONFIG", path)
	return root
}

func manyNames(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("repo%03d", i)
	}
	return names
}

func TestStoreFlagSelection(t *testing.T) {
	commands := map[string]func(...string) error{
		"claims":  func(a ...string) error { return runClaims(append([]string{"list"}, a...), &bytes.Buffer{}) },
		"enqueue": func(a ...string) error { return runEnqueue(append(a, "--workflow", "w", "T-1"), &bytes.Buffer{}) },
		"mcp":     func(a ...string) error { return runMCP(a) },
		"status":  func(a ...string) error { return runStatus(a, &bytes.Buffer{}) },
		"logs":    func(a ...string) error { return runLive(a, false, strings.NewReader(""), &bytes.Buffer{}) },
	}
	for _, tc := range []struct {
		name      string
		multiplex bool
		stores    []string
		commands  string
		args      []string
		want      string // fragment of the error
		usage     bool
	}{
		{"required", true, []string{"api", "web"}, "claims enqueue mcp", nil, "--store NAME: api, web", true},
		{"required among many", true, manyNames(100), "claims enqueue mcp", nil, "repo007 and 92 more", true},
		{"unknown", true, []string{"api", "web"}, "claims enqueue mcp status logs", []string{"--store", "nope"}, `unknown store "nope"; configured stores: api, web`, true},
		{"not supervised", false, []string{"api", "web"}, "claims status logs", []string{"--store", "web"}, "set multiplex.enable", true},
		// Selected: the error comes from the chosen store, which has no .beads.
		{"selected", true, []string{"api", "web"}, "claims enqueue mcp status", []string{"--store", "web"}, "read tracker web", false},
		{"sole tracker", false, []string{"api"}, "claims enqueue mcp status", []string{"--store", "api"}, "read tracker api", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeStoresConfig(t, tc.multiplex, "", tc.stores...)
			for _, name := range strings.Fields(tc.commands) {
				err := commands[name](tc.args...)
				var usage usageError
				if err == nil || !strings.Contains(err.Error(), tc.want) || errors.As(err, &usage) != tc.usage {
					t.Errorf("%s: error %v (usage %v), want %q (usage %v)", name, err, errors.As(err, &usage), tc.want, tc.usage)
				}
			}
		})
	}
}

func TestSelectedStoreMatchesItsDaemon(t *testing.T) {
	writeStoresConfig(t, true, "", "api", "web")
	cfg, _, err := loadConfig("")
	must(t, err)
	one, err := selectStore(cfg, "web")
	must(t, err)
	if machine, actor := hostIdentity(one); machine != "box" || actor != "lambe@box/web" {
		t.Fatalf("identity = %s, %s", machine, actor)
	}
	if one.Multiplexed() || daemon.LivePath("s", one) == daemon.LivePath("s", cfg) {
		t.Fatal("the selected store still uses the combined instance")
	}
}

func TestRunConfigForManyStores(t *testing.T) {
	root := writeStoresConfig(t, true, "", "api", "web")
	var usage usageError
	if _, _, err := parseRunConfig([]string{"--symphony"}); !errors.As(err, &usage) {
		t.Fatalf("--symphony with multiplex: %v", err)
	}
	// No store has a workflow yet; that is each store's own problem.
	if _, _, err := parseRunConfig(nil); err != nil {
		t.Fatalf("missing store workflows stopped startup: %v", err)
	}
	if _, _, err := parseRunConfig([]string{"missing.md"}); err == nil {
		t.Fatal("a missing explicit workflow was accepted")
	}
	shared := filepath.Join(root, "SHARED.md")
	must(t, os.WriteFile(shared, []byte("---\n---\nwork"), 0o600))
	cfg, _, err := parseRunConfig([]string{"SHARED.md"})
	must(t, err)
	for _, store := range cfg.Stores(os.Hostname) {
		if store.WorkflowPath != shared {
			t.Fatalf("store %s runs %s, want the explicit workflow", store.Store, store.WorkflowPath)
		}
	}
}

func TestStatusReportsUnreadableStoresInPlace(t *testing.T) {
	writeStoresConfig(t, true, "", "api", "web")
	var out bytes.Buffer
	err := runStatus(nil, &out)
	if readExitCode(err) != 1 || !strings.Contains(err.Error(), "2 of 2 stores could not be read: api, web") {
		t.Fatalf("error = %v", err)
	}
	for _, want := range []string{"== api (", "error: read tracker api", "== web (", "error: read tracker web"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := runStatus([]string{"--json"}, &out); readExitCode(err) != 1 {
		t.Fatalf("error = %v", err)
	}
	var doc daemon.StoresSnapshot
	must(t, json.Unmarshal(out.Bytes(), &doc))
	if len(doc.Stores) != 2 || doc.Stores[0].Name != "api" || doc.Stores[0].Error == "" || doc.Stores[0].Snapshot != nil {
		t.Fatalf("document = %+v", doc)
	}
}

func writeStoreLive(t *testing.T, cfg *config.Config, snap daemon.LiveSnapshot) {
	t.Helper()
	identity, err := proc.ProcessIdentity(os.Getpid())
	must(t, err)
	snap.PID, snap.Identity, snap.UpdatedAt, snap.TickAt = os.Getpid(), identity, time.Now(), time.Now()
	path := daemon.LivePath(daemon.DefaultStateDir(), cfg)
	must(t, os.MkdirAll(filepath.Dir(path), 0o700))
	data, err := json.Marshal(snap)
	must(t, err)
	must(t, os.WriteFile(path, data, 0o600))
}

func storeRun(id, tail string) daemon.LiveRun {
	return daemon.LiveRun{Progress: symphony.Progress{IssueID: id, Phase: "running", Attempt: 1}, Tail: tail, TailBytes: int64(len(tail)), UpdatedAt: time.Now()}
}

func TestLogsAcrossStores(t *testing.T) {
	writeStoresConfig(t, true, "", "api", "web")
	cfg, _, err := loadConfig("")
	must(t, err)
	stores := cfg.Stores(os.Hostname)
	writeStoreLive(t, cfg, daemon.LiveSnapshot{
		Runs:   []daemon.LiveRun{storeRun("api/T-1", "from api"), storeRun("web/T-1", "from web")},
		Stores: []daemon.LiveStore{{Name: "api", State: daemon.StoreActive}, {Name: "web", State: daemon.StoreActive}},
	})
	writeStoreLive(t, stores[1], daemon.LiveSnapshot{Runs: []daemon.LiveRun{storeRun("T-1", "from web")}})

	for _, tc := range []struct {
		args         []string
		want, absent string
	}{
		{nil, "api/T-1", "\x00"},
		{[]string{"--issue", "web/T-1"}, "from web", "from api"},
		{[]string{"--issue", "T-1"}, "use --issue STORE/ISSUE", "from"},
		{[]string{"--store", "web", "--issue", "T-1"}, "from web", "web/T-1"},
		{[]string{"--json", "--brief"}, `"Stores":[{"Name":"api"`, "from api"},
	} {
		var out bytes.Buffer
		must(t, runLive(tc.args, false, strings.NewReader(""), &out))
		if !strings.Contains(out.String(), tc.want) || strings.Contains(out.String(), tc.absent) {
			t.Errorf("logs %v:\n%s\nwant %q and not %q", tc.args, out.String(), tc.want, tc.absent)
		}
	}

	// The combined file repeats its stores' runs, so global lists only those.
	var out bytes.Buffer
	must(t, runGlobal([]string{"--json"}, &out))
	if got := strings.Count(out.String(), `"T-1"`); got != 1 || strings.Contains(out.String(), "web/T-1") {
		t.Fatalf("global shows %d copies of the run:\n%s", got, out.String())
	}
}

func TestSnapshotFileKeepsStores(t *testing.T) {
	data := `{"Runs":[],"Stores":[{"Name":"api","State":"down","Error":"gone"}]}`
	snap, _, err := readTUISnapshot(strings.NewReader(data))
	must(t, err)
	if len(snap.Stores) != 1 || snap.Stores[0].State != daemon.StoreDown {
		t.Fatalf("stores = %+v", snap.Stores)
	}
}

func TestDoctorSummarisesManyStores(t *testing.T) {
	names := append(manyNames(20), "nogate", "missing")
	root := writeStoresConfig(t, true, "stateapi:\n  enable: true\n", names...)
	for _, name := range names {
		if name == "missing" {
			continue
		}
		formulas := filepath.Join(root, name, ".beads", "formulas")
		must(t, os.MkdirAll(formulas, 0o750))
		must(t, os.WriteFile(filepath.Join(root, name, ".beads", "metadata.json"), []byte("{}"), 0o600))
		must(t, os.WriteFile(filepath.Join(root, name, "WORKFLOW.md"), []byte(workflowTemplate), 0o600))
		if name != "nogate" {
			must(t, os.WriteFile(filepath.Join(formulas, "g.formula.toml"), []byte("[gate]\ntype = \"shell\"\ncommand = \"true\"\n"), 0o600))
		}
	}
	cfg, path, err := loadConfig("")
	must(t, err)
	fixture := newDoctorFixture(t, "")
	env := fixture.env
	env.stateDir = daemon.DefaultStateDir()
	lock, err := daemon.AcquireStateLock(filepath.Join(env.stateDir, daemon.InstanceLockName(cfg)))
	must(t, err)
	defer func() { _ = lock.Release() }()
	writeStoreLive(t, cfg, daemon.LiveSnapshot{Stores: []daemon.LiveStore{
		{Name: "repo000", State: daemon.StoreIdle},
		{Name: "missing", State: daemon.StoreDown, Error: "read tracker missing"},
	}})

	lines := map[string][]checkResult{}
	for _, r := range diagnose(t.Context(), env, path) {
		lines[r.Name] = append(lines[r.Name], r)
	}
	for _, tc := range []struct {
		check, status, want string
	}{
		{"workflow", statusOK, "21 of 22 stores ok"},
		{"workflow", statusFail, "missing: "},
		{"tracker", statusOK, "21 of 22 stores ok"},
		{"tracker", statusFail, "missing: "},
		{"gates", statusOK, "20 of 22 stores ok"},
		{"gates", statusFail, "nogate: "},
		{"daemon", statusOK, "running"},
		{"loop", statusOK, "last loop tick"},
		{"stores", statusOK, "1 of 2 stores supervised"},
		{"stores", statusFail, "missing is down: read tracker missing"},
		{"stateapi", statusWarn, "21 stores: enabled but no descriptor"},
	} {
		found := false
		for _, r := range lines[tc.check] {
			found = found || r.Status == tc.status && strings.Contains(r.Detail, tc.want)
		}
		if !found {
			t.Errorf("no %s %s line with %q: %+v", tc.check, tc.status, tc.want, lines[tc.check])
		}
	}
	for name, rs := range lines {
		if len(rs) > 2 {
			t.Errorf("%s takes %d lines: %+v", name, len(rs), rs)
		}
	}
}

func TestExampleStoresConfigIsValid(t *testing.T) {
	cfg, err := config.Load(config.Options{File: "../../examples/multi-store/lambe.yaml", Env: []string{}})
	must(t, err)
	if !cfg.Multiplexed() || len(cfg.Stores(os.Hostname)) != 3 {
		t.Fatalf("example supervises %d stores", len(cfg.Stores(os.Hostname)))
	}
}
