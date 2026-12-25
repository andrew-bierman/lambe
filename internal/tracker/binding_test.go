package tracker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// decoyBD runs the unwrapped bd in dir. BEADS_DIR is always explicit, so
// this helper itself can never reach a tracker outside the test.
func decoyBD(t *testing.T, dir, beadsDir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(realBD, args...) // #nosec G204 -- fixed test argv
	cmd.Dir = dir
	cmd.Env = mergeEnv(os.Environ(), []string{"BEADS_DIR=" + beadsDir, "BEADS_ACTOR=decoy"})
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bd %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// TestBDLocalNeverBindsToAParentTracker puts a decoy tracker above the
// configured path and uses the real bd, whose own search would find it.
func TestBDLocalNeverBindsToAParentTracker(t *testing.T) {
	needBD(t)
	parent := t.TempDir()
	decoy := filepath.Join(parent, ".beads")
	decoyBD(t, parent, decoy, "init", "--non-interactive", "-p", "decoy")
	before := decoyBD(t, parent, decoy, "list", "--all", "--limit", "0", "--json")

	for name, prepare := range map[string]string{
		"no tracker":    "",
		"only formulas": filepath.Join(".beads", "formulas"),
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(parent, strings.ReplaceAll(name, " ", "-"))
			if err := os.MkdirAll(filepath.Join(dir, prepare), 0o700); err != nil {
				t.Fatal(err)
			}
			l, err := NewLocal(realBD, dir, "lambe@bind")
			if err != nil {
				t.Fatal(err)
			}
			// Commands that never call Init must fail, not use the parent.
			if issue, err := l.CreateTask(t.Context(), "stray", nil); err == nil {
				t.Fatalf("created %s before Init; it can only be in the parent tracker", issue.ID)
			}
			if err := l.Init(t.Context()); err != nil {
				t.Fatalf("Init: %v", err)
			}
			issue, err := l.CreateTask(t.Context(), "mine", nil)
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(issue.ID, "decoy-") {
				t.Fatalf("task %s was created in the parent tracker", issue.ID)
			}
			if err := l.Init(t.Context()); err != nil {
				t.Fatalf("second Init: %v", err)
			}
		})
	}
	if after := decoyBD(t, parent, decoy, "list", "--all", "--limit", "0", "--json"); after != before {
		t.Fatalf("parent tracker changed:\nbefore %s\nafter %s", before, after)
	}
}

// TestBDLocalKeepsSharedLayouts covers the layouts where the tracker is
// legitimately outside the configured path.
func TestBDLocalKeepsSharedLayouts(t *testing.T) {
	needBD(t)
	root := t.TempDir()
	hub := filepath.Join(root, "hub")
	redirected := filepath.Join(root, "redirected")
	sub := filepath.Join(hub, "sub")
	worktree := filepath.Join(root, "worktree")
	for _, d := range []string{sub, filepath.Join(redirected, ".beads")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		t.Helper()
		args = append([]string{"-C", hub, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "core.hooksPath=/dev/null"}, args...)
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil { // #nosec G204 -- fixed test argv
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	git("commit", "-q", "--allow-empty", "-m", "base")
	git("worktree", "add", "-q", worktree)
	hubBeads := filepath.Join(hub, ".beads")
	decoyBD(t, hub, hubBeads, "init", "--non-interactive", "-p", "hub")
	if err := os.WriteFile(filepath.Join(redirected, ".beads", "redirect"), []byte(hubBeads+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, dir string) {
		t.Helper()
		l, err := NewLocal(realBD, dir, "lambe@layout")
		if err != nil {
			t.Fatal(err)
		}
		if err := l.Init(t.Context()); err != nil {
			t.Fatalf("Init: %v", err)
		}
		issue, err := l.CreateTask(t.Context(), "shared", nil)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(issue.ID, "hub-") {
			t.Fatalf("task %s is not in the shared tracker", issue.ID)
		}
	}
	t.Run("repository subdirectory", func(t *testing.T) { check(t, sub) })
	t.Run("linked worktree", func(t *testing.T) { check(t, worktree) })
	t.Run("redirect", func(t *testing.T) { check(t, redirected) })
	t.Run("exported BEADS_DIR", func(t *testing.T) {
		t.Setenv("BEADS_DIR", hubBeads)
		check(t, t.TempDir())
	})
}
