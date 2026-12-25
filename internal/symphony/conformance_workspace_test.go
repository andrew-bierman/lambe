package symphony

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

func confManager(t *testing.T) (*WorkspaceManager, *confLog) {
	t.Helper()
	out, log := confLogger()
	return NewWorkspaceManager(filepath.Join(t.TempDir(), "root"), log), out
}

func confRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test fixture
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func confExists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return err == nil
}

// §17.2: workspace keys are deterministic, safe, contained in the root, and
// distinct for distinct identifiers that sanitize to the same text.
func TestConformanceWorkspaceKeys(t *testing.T) {
	t.Parallel()
	m, _ := confManager(t)
	allowed := regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	long := strings.Repeat("x", 400)
	seen := map[string]string{}
	for _, id := range []string{
		"WORK-1", "A/1", "A:1", "A 1", "A_1", "é", "è", "", ".", "..", "---", "/", "../../etc/passwd",
		"/etc/passwd", "a\x00b", "a\nb", "-rf", "rf", long + "a", long + "b", long + "/",
	} {
		// One provider ID for all, so only the identifier can separate them.
		key := symphonyWorkspaceKey(id, "opaque")
		if key != symphonyWorkspaceKey(id, "opaque") {
			t.Errorf("key for %q is not deterministic", id)
		}
		if !allowed.MatchString(key) || len(key) > 255 {
			t.Errorf("key for %q is not a safe directory name: %q", id, key)
		}
		if other, dup := seen[key]; dup {
			t.Errorf("identifiers %q and %q share the key %q", id, other, key)
		}
		seen[key] = id
		ws, err := m.Ensure(t.Context(), key, nil)
		if err != nil {
			t.Errorf("Ensure(%q): %v", id, err)
			continue
		}
		if ws.Dir != filepath.Join(m.Root, key) || !ws.IsNew {
			t.Errorf("workspace for %q = %+v, want a new directory %q under the root", id, ws, key)
		}
	}
	// Lambe always adds the provider-ID suffix, but an identifier that needs no
	// sanitization stays readable and gets no identifier hash of its own.
	if key := symphonyWorkspaceKey("WORK-1", "opaque"); !regexp.MustCompile(`^WORK-1_[0-9a-f]{32}$`).MatchString(key) {
		t.Errorf("key for a safe identifier = %q", key)
	}
}

// §17.2: an existing non-directory at the workspace path fails safely: it is
// neither replaced nor removed, and no hook runs.
func TestConformanceWorkspaceNonDirectory(t *testing.T) {
	t.Parallel()
	m, _ := confManager(t)
	if err := os.MkdirAll(m.Root, 0o750); err != nil {
		t.Fatal(err)
	}
	path, marker := filepath.Join(m.Root, "WORK-1"), filepath.Join(t.TempDir(), "marker")
	if err := os.WriteFile(path, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	hooks := map[HookName]string{HookAfterCreate: "touch " + marker, HookBeforeRemove: "touch " + marker}
	if ws, err := m.Ensure(t.Context(), "WORK-1", hooks); err == nil {
		t.Errorf("Ensure accepted a regular file: %+v", ws)
	}
	if err := m.Remove(t.Context(), "WORK-1", hooks); err == nil {
		t.Error("Remove accepted a regular file")
	}
	if got := confRead(t, path); got != "precious" {
		t.Errorf("file content = %q", got)
	}
	if confExists(t, marker) {
		t.Error("a hook ran for a path that is not a workspace")
	}
}

// §17.2 hook failure policy: failures and timeouts of after_create and
// before_run surface, those of after_run and before_remove are logged and
// ignored. All four run in the workspace directory.
func TestConformanceHookFailurePolicy(t *testing.T) {
	t.Parallel()
	for _, failure := range []struct {
		name, command, want string
		timeout             time.Duration
	}{
		{"failure", "echo hook-diagnostic; exit 3", "hook-diagnostic", time.Minute},
		// Long enough for a login shell to start on a busy machine.
		{"timeout", "sleep 60", "timed out after 2s", 2 * time.Second},
	} {
		for _, hook := range []struct {
			name  HookName
			fatal bool
		}{{HookAfterCreate, true}, {HookBeforeRun, true}, {HookAfterRun, false}, {HookBeforeRemove, false}} {
			t.Run(string(hook.name)+" "+failure.name, func(t *testing.T) {
				t.Parallel()
				m, out := confManager(t)
				m.HookTimeout = failure.timeout
				cwd := filepath.Join(t.TempDir(), "cwd")
				hooks := map[HookName]string{hook.name: "pwd -P > " + cwd + "; " + failure.command}

				start := time.Now()
				ws, err := m.Ensure(t.Context(), "WORK-1", hooks)
				dir := filepath.Join(m.Root, "WORK-1")
				if hook.name != HookAfterCreate {
					if err != nil || ws.Dir != dir {
						t.Fatalf("workspace = %+v, %v", ws, err)
					}
				}
				switch hook.name {
				case HookAfterCreate:
					if confExists(t, dir) {
						t.Error("a partially created workspace was left behind")
					}
				case HookBeforeRun:
					err = m.RunBeforeRun(t.Context(), dir, hooks)
				case HookAfterRun:
					m.RunAfterRun(t.Context(), dir, hooks)
				case HookBeforeRemove:
					err = m.Remove(t.Context(), "WORK-1", hooks)
					if confExists(t, dir) {
						t.Error("the failed hook blocked cleanup")
					}
				}
				if elapsed := time.Since(start); elapsed > 30*time.Second {
					t.Errorf("hook was not bounded: %s", elapsed)
				}
				if hook.fatal && (err == nil || !strings.Contains(err.Error(), failure.want)) {
					t.Errorf("error = %v, want %q", err, failure.want)
				}
				if !hook.fatal {
					if err != nil {
						t.Errorf("error = %v, want it ignored", err)
					}
					if got := out.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, failure.want) {
						t.Errorf("log = %q, want a warning with %q", got, failure.want)
					}
				}
				root, err := filepath.EvalSymlinks(filepath.Dir(m.Root))
				if err != nil {
					t.Fatal(err)
				}
				if got, want := strings.TrimSpace(confRead(t, cwd)), filepath.Join(root, "root", "WORK-1"); got != want {
					t.Errorf("hook cwd = %q, want %q", got, want)
				}
			})
		}
	}
}

// §9.4 and §15.4: hook start is logged, and hook output is bounded in the
// error that reaches the logs, keeping the end where the failure is.
func TestConformanceHookLogging(t *testing.T) {
	t.Parallel()
	m, out := confManager(t)
	dir := t.TempDir()
	if err := m.RunBeforeRun(t.Context(), dir, map[HookName]string{HookBeforeRun: "true"}); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "hook started") || !strings.Contains(got, "hook=before_run") || !strings.Contains(got, dir) {
		t.Errorf("log = %q, want the hook start", got)
	}
	err := m.RunBeforeRun(t.Context(), dir, map[HookName]string{
		HookBeforeRun: "head -c 200000 /dev/zero | tr '\\0' x; echo final-cause; exit 1",
	})
	if err == nil || !strings.HasSuffix(err.Error(), "final-cause") || !strings.Contains(err.Error(), "[truncated]") {
		t.Fatalf("error does not keep the end of the output: %.200v", err)
	}
	if n := len(err.Error()); n > 8192 {
		t.Errorf("error is %d bytes", n)
	}
}

// §17.2: before_run runs before each attempt and its failure or timeout aborts
// that attempt before the agent launches; after_run still runs, and its own
// failure does not affect the outcome. after_create runs once.
func TestConformanceHooksAroundAttempts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, failure, timeout string }{
		{"failure", "exit 1", "60000"},
		{"timeout", "sleep 60", "3000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			trace := filepath.Join(t.TempDir(), "trace")
			record := func(req TurnRequest) TurnResult {
				file, err := os.OpenFile(trace, os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304 -- test fixture
				if err != nil {
					t.Error(err)
					return TurnResult{Exit: TurnFailure}
				}
				_, _ = file.WriteString("agent\n")
				_ = file.Close()
				return failTurn(req)
			}
			f := newFixture(t, "unused", record, record)
			enableSymphonyFixture(f)
			// The first before_run fails; later ones succeed.
			writeWorkflow(t, f.wfPath, `---
hooks:
  timeout_ms: `+tc.timeout+`
  after_create: echo after_create >> `+trace+`
  before_run: |
    echo before_run >> `+trace+`
    if [ ! -e prepared ]; then touch prepared; `+tc.failure+`; fi
  after_run: echo after_run >> `+trace+`; exit 1
---
Work on {{ issue.identifier }}.`)
			for range 3 {
				if err := f.loop.Tick(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			want := "after_create before_run after_run before_run agent after_run before_run agent after_run"
			if got := strings.Join(strings.Fields(confRead(t, trace)), " "); got != want {
				t.Fatalf("order = %s\nwant    %s", got, want)
			}
		})
	}
}

// §17.2: the agent launches in the per-issue workspace path, under the root,
// for hostile and colliding identifiers alike.
func TestConformanceAgentLaunchDirectory(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "Work on {{ issue.identifier }}.", failTurn, failTurn, failTurn)
	enableSymphonyFixture(f)
	delete(f.tr.issues, "i-1")
	identifiers := map[string]string{"n-1": "TEAM/1", "n-2": "TEAM:1", "n-3": "../../outside"}
	for id, identifier := range identifiers {
		f.tr.issues[id] = tracker.Issue{ID: id, Identifier: identifier, Title: "t", State: "Todo", Dispatchable: true}
	}
	if err := f.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	dirs := map[string]string{}
	for _, call := range f.runner.recorded() {
		if filepath.Dir(call.Workspace) != f.spaces.Root {
			t.Errorf("%q launched in %q, want a direct child of %q", call.Issue.Identifier, call.Workspace, f.spaces.Root)
		}
		if other, dup := dirs[call.Workspace]; dup {
			t.Errorf("%q and %q share %q", call.Issue.Identifier, other, call.Workspace)
		}
		if info, err := os.Stat(call.Workspace); err != nil || !info.IsDir() {
			t.Errorf("workspace %q: %v", call.Workspace, err)
		}
		dirs[call.Workspace] = call.Issue.Identifier
	}
	if len(dirs) != len(identifiers) {
		t.Fatalf("launches = %v, want one per issue", dirs)
	}
}

// §17.2: a workspace path that leads out of the root, or is not a directory,
// is rejected before the agent launches.
func TestConformanceAgentLaunchRejectsUnsafePath(t *testing.T) {
	t.Parallel()
	for name, occupy := range map[string]func(path, outside string) error{
		"symlink out of the root": func(path, outside string) error { return os.Symlink(outside, path) },
		"regular file":            func(path, _ string) error { return os.WriteFile(path, nil, 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "work", failTurn)
			enableSymphonyFixture(f)
			outside := t.TempDir()
			writeWorkflow(t, f.wfPath, "---\nhooks: {before_run: touch escaped, after_run: touch escaped}\n---\nwork")
			if err := os.MkdirAll(f.spaces.Root, 0o750); err != nil {
				t.Fatal(err)
			}
			path := f.workspaceDir(symphonyWorkspaceKey("PROJECT/1", "i-1"))
			if err := occupy(path, outside); err != nil {
				t.Fatal(err)
			}
			if err := f.loop.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			if n := f.runner.count(); n != 0 {
				t.Errorf("agent launched %d times", n)
			}
			if confExists(t, filepath.Join(outside, "escaped")) {
				t.Error("a hook ran outside the workspace root")
			}
			// The same issue runs once the path is free, so the test is not
			// passing for want of a dispatch.
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := f.loop.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			if n := f.runner.count(); n != 1 {
				t.Errorf("agent launched %d times after the path was freed, want 1", n)
			}
		})
	}
}

// §9.2: a canceled after_create leaves no directory, so the next attempt
// creates the workspace again and re-runs the hook.
func TestConformanceCanceledAfterCreateIsRetried(t *testing.T) {
	t.Parallel()
	m, _ := confManager(t)
	started := filepath.Join(t.TempDir(), "started")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := m.Ensure(ctx, "WORK-1", map[HookName]string{HookAfterCreate: "touch " + started + "; sleep 60"})
		done <- err
	}()
	confEventually(t, "after_create to start", func() bool { return confExists(t, started) })
	cancel()
	if err := <-done; err == nil {
		t.Fatal("canceled creation succeeded")
	}
	ws, err := m.Ensure(t.Context(), "WORK-1", map[HookName]string{HookAfterCreate: "touch ready"})
	if err != nil || !ws.IsNew || !confExists(t, filepath.Join(ws.Dir, "ready")) {
		t.Fatalf("workspace after cancellation = %+v, %v", ws, err)
	}
}
