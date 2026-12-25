package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixedHost() (string, error) { return "box.example", nil }

func writeStoresConfig(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestStoresNarrowsPerTracker(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	a, b, c := filepath.Join(dir, "a"), filepath.Join(dir, "b"), filepath.Join(dir, "c")
	for _, p := range []string{a, b, c} {
		if err := os.Mkdir(p, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	own := filepath.Join(a, "WORKFLOW.md")
	if err := os.WriteFile(own, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	body := "multiplex: {enable: true}\ntrackers:\n" +
		"  - {name: a, type: repo, path: " + a + "}\n" +
		"  - {name: b, type: repo, path: " + b + ", workflow_path: flows/b.md}\n" +
		"  - {name: c, type: repo, path: " + c + "}\n"
	cfg, err := Load(Options{File: writeStoresConfig(t, dir, body), Env: []string{"LAMBE_MULTIPLEX_MAX_WORKERS=3"}})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Multiplexed() || cfg.Multiplex.MaxWorkers != 3 || cfg.Multiplex.IdlePoll != defaultMultiplexIdlePoll {
		t.Fatalf("multiplex = %+v", cfg.Multiplex)
	}
	stores := cfg.Stores(fixedHost)
	want := []struct{ name, actor, workflow string }{
		{"a", "lambe@box/a", own},
		{"b", "lambe@box/b", filepath.Join(dir, "flows", "b.md")},
		{"c", "lambe@box/c", filepath.Join(c, "WORKFLOW.md")},
	}
	if len(stores) != len(want) {
		t.Fatalf("stores = %d", len(stores))
	}
	for i, w := range want {
		s := stores[i]
		if s.Store != w.name || s.Actor != w.actor || s.WorkflowPath != w.workflow ||
			len(s.Trackers) != 1 || s.Trackers[0].Name != w.name || s.Multiplexed() {
			t.Errorf("store %d = %s %s %s %v, want %+v", i, s.Store, s.Actor, s.WorkflowPath, s.Trackers, w)
		}
	}

	cfg.UseWorkflow("/shared.md")
	stores = cfg.Stores(fixedHost)
	if stores[0].WorkflowPath != "/shared.md" || stores[1].WorkflowPath != want[1].workflow {
		t.Errorf("shared workflow: a=%s b=%s", stores[0].WorkflowPath, stores[1].WorkflowPath)
	}
}

func TestStoresLeavesOrdinaryConfigAlone(t *testing.T) {
	t.Parallel()
	one := []Tracker{{Name: "a", Path: "a"}}
	for name, cfg := range map[string]*Config{
		"off":          {Trackers: append(one, Tracker{Name: "b", Path: "b"})},
		"single store": {Trackers: one, Multiplex: Multiplex{Enable: true}},
	} {
		if got := cfg.Stores(fixedHost); len(got) != 1 || got[0] != cfg {
			t.Errorf("%s: Stores must return the configuration unchanged", name)
		}
	}
}

func TestMultiplexValidation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0o750); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	two := func(name, path string) string {
		return "trackers:\n  - {name: one, type: repo, path: " + target + "}\n  - {name: " + name + ", type: repo, path: " + path + "}\n"
	}
	for _, tc := range []struct{ name, body, want string }{
		{"valid", "multiplex: {enable: true}\n" + two("two", dir), ""},
		{"same store through a link", "multiplex: {enable: true}\n" + two("two", link), `same store as tracker "one"`},
		{"same store while off", two("two", link), ""},
		{"slash in name", "multiplex: {enable: true}\n" + two("a/b", dir), "must not contain"},
		{"space in name", "multiplex: {enable: true}\n" + two("a b", dir), "must not contain"},
		{"no workers", "multiplex: {enable: true, max_workers: 0}\n" + two("two", dir), "max_workers must be >= 1"},
		{"idle below tick", "multiplex: {enable: true, idle_poll: 1s}\n" + two("two", dir), "at least the tick interval"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := Load(Options{File: writeStoresConfig(t, t.TempDir(), tc.body), Env: []string{}})
			switch {
			case tc.want == "" && err != nil:
				t.Fatal(err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}
