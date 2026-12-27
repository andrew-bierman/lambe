package symphony

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
)

func TestSanitizeKey(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		key   string
		want  string
		exact bool
	}{
		{name: "allowed characters unchanged", key: "issue-42_v3.1", want: "issue-42_v3.1", exact: true},
		{name: "slashes and spaces become dashes plus hash", key: "feat/build the UI", want: "feat-build-the-UI-", exact: false},
		{name: "unicode is replaced", key: "héllo", want: "h-llo-", exact: false},
		{name: "traversal is neutralized", key: "../../etc/passwd", want: "..-..-etc-passwd-", exact: false},
		{name: "empty key falls back", key: "///", want: "issue-", exact: false},
		{name: "current directory is not a key", key: ".", want: "issue-", exact: false},
		{name: "parent directory is not a key", key: "..", want: "issue-", exact: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := SanitizeKey(tt.key)
			if tt.exact {
				if got != tt.want {
					t.Errorf("SanitizeKey(%q) = %q, want %q", tt.key, got, tt.want)
				}
				return
			}
			if !strings.HasPrefix(got, tt.want) {
				t.Errorf("SanitizeKey(%q) = %q, want prefix %q", tt.key, got, tt.want)
			}
			suffix := strings.TrimPrefix(got, tt.want)
			if len(suffix) < 16 { // 64-bit hash = 16 hex characters
				t.Errorf("SanitizeKey(%q) suffix %q shorter than 64 bits", tt.key, suffix)
			}
		})
	}
}

func TestWorkspaceRejectsSymlinkAndKeepsRoot(t *testing.T) {
	t.Parallel()
	root, outside := t.TempDir(), t.TempDir()
	m := NewWorkspaceManager(root, nil)
	key := "ISSUE-42"
	if err := os.Symlink(outside, filepath.Join(root, key)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Ensure(t.Context(), key, nil); err == nil {
		t.Fatal("workspace creation accepted a symlink")
	}
	if err := m.Remove(t.Context(), key, map[HookName]string{HookBeforeRemove: "touch outside-marker"}); err == nil {
		t.Fatal("workspace removal accepted a symlink")
	}
	if _, err := os.Stat(filepath.Join(outside, "outside-marker")); !os.IsNotExist(err) {
		t.Fatalf("before_remove touched the symlink target: %v", err)
	}
	if err := m.Remove(t.Context(), ".", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, key)); err != nil {
		t.Fatalf("removing a dot-key removed the workspace root: %v", err)
	}
}

func TestSanitizeKeyCollisionDisambiguation(t *testing.T) {
	t.Parallel()
	// Both keys sanitize to "a-b" but must not share a workspace.
	a := SanitizeKey("a b")
	b := SanitizeKey("a/b")
	if a == b {
		t.Fatalf("collision not disambiguated: %q == %q (from %q and %q)", a, b, "a b", "a/b")
	}
	if !strings.HasPrefix(a, "a-b-") || !strings.HasPrefix(b, "a-b-") {
		t.Errorf("unexpected sanitized forms: %q, %q", a, b)
	}
	if SanitizeKey("a b") != a || SanitizeKey("a/b") != b {
		t.Error("sanitization is not deterministic")
	}
}

func TestWorkspaceEnsureAfterCreateOnlyOnNewDir(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	m := NewWorkspaceManager(root, nil)
	hooks := map[HookName]string{HookAfterCreate: "echo created >> .marker"}

	ws, err := m.Ensure(context.Background(), "issue/1", hooks)
	if err != nil {
		t.Fatal(err)
	}
	if !ws.IsNew {
		t.Error("first Ensure should report IsNew")
	}
	again, err := m.Ensure(context.Background(), "issue/1", hooks)
	if err != nil {
		t.Fatal(err)
	}
	if again.IsNew {
		t.Error("second Ensure should reuse the existing workspace")
	}
	data, err := os.ReadFile(filepath.Join(ws.Dir, ".marker"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), "created") != 1 {
		t.Errorf("after_create ran %d times, want 1", strings.Count(string(data), "created"))
	}
}

func TestWorkspaceAfterCreateFailureRetriedLater(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	m := NewWorkspaceManager(root, nil)
	gate := filepath.Join(root, "fail-create")
	if err := os.WriteFile(gate, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	hooks := map[HookName]string{HookAfterCreate: "test ! -e " + gate}

	if _, err := m.Ensure(context.Background(), "issue/2", hooks); err == nil {
		t.Fatal("after_create failure should be fatal to creation")
	}
	// The failed directory was removed so a later retry re-runs after_create.
	if _, err := os.Stat(filepath.Join(root, SanitizeKey("issue/2"))); !os.IsNotExist(err) {
		t.Errorf("failed workspace directory still present: %v", err)
	}
	if err := os.Remove(gate); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Ensure(context.Background(), "issue/2", hooks); err != nil {
		t.Fatalf("retry after fixing the hook: %v", err)
	}
}

func TestWorkspaceRemoveIgnoresBeforeRemoveFailure(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	m := NewWorkspaceManager(root, nil)
	hooks := map[HookName]string{HookBeforeRemove: "exit 1"}
	if _, err := m.Ensure(context.Background(), "issue/3", nil); err != nil {
		t.Fatal(err)
	}
	if err := m.Remove(context.Background(), "issue/3", hooks); err != nil {
		t.Errorf("Remove should ignore before_remove failure: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, SanitizeKey("issue/3"))); !os.IsNotExist(err) {
		t.Error("workspace not removed")
	}
}

func TestWorkspaceHookTimeout(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	m := NewWorkspaceManager(root, nil)
	m.HookTimeout = 50 * time.Millisecond
	dir := filepath.Join(root, "ws")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	err := m.RunHook(context.Background(), HookBeforeRun, dir, "sleep 5", m.HookTimeout)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("hook error = %v, want a timeout", err)
	}
}

func TestWorkspaceHookCancelIsNotATimeout(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	m := NewWorkspaceManager(dir, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := m.RunHook(ctx, HookAfterRun, dir, "sleep 5", time.Minute)
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "timed out") {
		t.Fatalf("hook error = %v, want a cancellation, not a timeout", err)
	}
}

func TestWorkspaceSweep(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	m := NewWorkspaceManager(root, nil)
	stale := filepath.Join(root, "stale-ws")
	live := filepath.Join(root, "live-ws")
	for _, dir := range []string{stale, live} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Sweep(func(dirName string) bool { return dirName == "live-ws" }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("stale workspace survived the sweep")
	}
	if _, err := os.Stat(live); err != nil {
		t.Error("live workspace was swept")
	}
}

// TestInterruptedCreationStartsOver kills the process that is creating a
// workspace, as a crash or power loss does to a daemon: nothing cleans up.
func TestInterruptedCreationStartsOver(t *testing.T) {
	const childEnv, hook = "LAMBE_TEST_CREATE_CHILD", "echo $$ >self.tmp && mv self.tmp self; exec sleep 60"
	if os.Getenv(childEnv) != "" { // the child runs in the workspace root
		_, err := NewWorkspaceManager(".", nil).Ensure(t.Context(), "k", map[HookName]string{HookAfterCreate: hook})
		t.Fatalf("creation was not interrupted: %v", err)
	}
	root := t.TempDir()
	child := exec.Command(os.Args[0], "-test.run=^TestInterruptedCreationStartsOver$") //nolint:gosec // G204: this test binary
	child.Dir = root
	child.Env = append(os.Environ(), childEnv+"=1")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	var data []byte
	for deadline := time.Now().Add(30 * time.Second); len(data) == 0; time.Sleep(10 * time.Millisecond) {
		data, _ = os.ReadFile(filepath.Join(root, "k", "self")) //nolint:gosec // G304: test file
		if time.Now().After(deadline) {
			_ = child.Process.Kill()
			t.Fatal("after_create did not start")
		}
	}
	_ = child.Process.Kill()
	_ = child.Wait()
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		t.Fatalf("hook pid %q: %v", data, err)
	}
	_ = proc.KillProcess(pid, syscall.SIGKILL)

	m := NewWorkspaceManager(root, nil)
	hooks := map[HookName]string{HookAfterCreate: "echo ran >>created"}
	ws, err := m.Ensure(t.Context(), "k", hooks)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ws.Dir, "self")); !ws.IsNew || !os.IsNotExist(err) {
		t.Fatalf("half-created workspace reused: new %v, leftover %v", ws.IsNew, err)
	}
	if ws, err = m.Ensure(t.Context(), "k", hooks); err != nil || ws.IsNew {
		t.Fatalf("finished workspace not reused: %+v, %v", ws, err)
	}
	if data, _ := os.ReadFile(filepath.Join(ws.Dir, "created")); string(data) != "ran\n" { //nolint:gosec // G304: test file
		t.Fatalf("after_create runs = %q", data)
	}
}

// TestUndeletableWorkspaceIsNotReused leaves a read-only directory, such as a
// Go module cache, in a workspace that has to be deleted.
func TestUndeletableWorkspaceIsNotReused(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete anything")
	}
	const lock = "mkdir ro && touch ro/file && chmod 555 ro"
	tests := map[string]func(*WorkspaceManager) error{
		"failed creation": func(m *WorkspaceManager) error {
			_, err := m.Ensure(t.Context(), "k", map[HookName]string{HookAfterCreate: lock + "; exit 1"})
			return err
		},
		"removal": func(m *WorkspaceManager) error {
			if _, err := m.Ensure(t.Context(), "k", map[HookName]string{HookAfterCreate: lock}); err != nil {
				t.Fatal(err)
			}
			return m.Remove(t.Context(), "k", nil)
		},
	}
	for name, leave := range tests {
		t.Run(name, func(t *testing.T) {
			m := NewWorkspaceManager(t.TempDir(), nil)
			ro := filepath.Join(m.Root, "k", "ro")
			t.Cleanup(func() { _ = os.Chmod(ro, 0o700) }) //nolint:gosec // G302: a directory
			if err := leave(m); err == nil {
				t.Fatal("deleting the workspace should have failed")
			}
			hooks := map[HookName]string{HookAfterCreate: "touch fresh"}
			if ws, err := m.Ensure(t.Context(), "k", hooks); err == nil {
				t.Fatalf("leftover workspace handed out: %+v", ws)
			}
			if err := os.Chmod(ro, 0o700); err != nil { //nolint:gosec // G302: a directory
				t.Fatal(err)
			}
			ws, err := m.Ensure(t.Context(), "k", hooks)
			if err != nil || !ws.IsNew {
				t.Fatalf("after the obstacle is gone: %+v, %v", ws, err)
			}
			if _, err := os.Stat(filepath.Join(ws.Dir, "fresh")); err != nil {
				t.Fatal("after_create did not run again")
			}
		})
	}
}
