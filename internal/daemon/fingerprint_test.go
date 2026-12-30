package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
)

func writeWatched(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Each case changes one thing about the watched files of a command store whose
// tasks.db exists and whose tasks.db-wal does not.
func TestWatchFingerprintFollowsFileState(t *testing.T) {
	t.Parallel()
	stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
	rewrite := func(path, body string, at time.Time) error {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			return err
		}
		return os.Chtimes(path, at, at)
	}
	for _, tc := range []struct {
		name    string
		edit    func(db string) error
		changes bool
	}{
		{"nothing", func(string) error { return nil }, false},
		{"same state rewritten", func(db string) error { return rewrite(db, "one", stamp) }, false},
		{"unlisted file", func(db string) error { return rewrite(db+"-shm", "x", stamp) }, false},
		{"append with the old time", func(db string) error { return rewrite(db, "one more", stamp) }, true},
		{"same size, later time", func(db string) error { return rewrite(db, "two", stamp.Add(time.Second)) }, true},
		{"mode", func(db string) error { return os.Chmod(db, 0o400) }, true},
		{"create", func(db string) error { return rewrite(db+"-wal", "", stamp) }, true},
		{"delete", os.Remove, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			db := filepath.Join(dir, "tasks.db")
			if err := rewrite(db, "one", stamp); err != nil {
				t.Fatal(err)
			}
			tr := config.Tracker{Type: "command", Path: dir, Watch: []string{"tasks.db", "tasks.db-wal"}}

			before, ok := storeFingerprint(tr)
			if !ok {
				t.Fatal("a command store with watch must have a fingerprint")
			}
			if err := tc.edit(db); err != nil {
				t.Fatal(err)
			}
			after, ok := storeFingerprint(tr)
			if !ok {
				t.Fatal("the fingerprint must survive the change")
			}
			if changed := after != before; changed != tc.changes {
				t.Errorf("fingerprint changed = %t, want %t", changed, tc.changes)
			}
			if again, _ := storeFingerprint(tr); again != after {
				t.Error("repeated reads of the same state must agree")
			}
		})
	}
}

func TestWatchFingerprintResolvesPaths(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".beads"), 0o750); err != nil {
		t.Fatal(err)
	}
	writeWatched(t, filepath.Join(dir, ".beads", "beads.db"), "one")
	writeWatched(t, filepath.Join(outside, "tasks.db"), "one")
	if err := os.Symlink(filepath.Join(outside, "tasks.db"), filepath.Join(dir, "link.db")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, watch, written string }{
		{"relative to the tracker", ".beads/beads.db", filepath.Join(dir, ".beads", "beads.db")},
		{"absolute", filepath.Join(outside, "tasks.db"), filepath.Join(outside, "tasks.db")},
		{"through a symbolic link", "link.db", filepath.Join(outside, "tasks.db")},
	} {
		// Sequential: two cases write the same file.
		t.Run(tc.name, func(t *testing.T) {
			tr := config.Tracker{Type: "command", Path: dir, Watch: []string{tc.watch}}
			before, ok := storeFingerprint(tr)
			if !ok {
				t.Fatal("no fingerprint")
			}
			info, err := os.Stat(tc.written)
			if err != nil {
				t.Fatal(err)
			}
			later := info.ModTime().Add(time.Second)
			if err := os.Chtimes(tc.written, later, later); err != nil {
				t.Fatal(err)
			}
			if after, _ := storeFingerprint(tr); after == before {
				t.Error("a write to the watched file must change the fingerprint")
			}
		})
	}
}

func TestStoresWithoutAWatchSignalArePolled(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeWatched(t, filepath.Join(dir, "tasks.db"), "one")
	for _, tc := range []struct {
		name string
		tr   config.Tracker
	}{
		{"command without watch", config.Tracker{Type: "command", Path: dir}},
		{"command with an empty watch", config.Tracker{Type: "command", Path: dir, Watch: []string{}}},
		{"unreadable state", config.Tracker{Type: "command", Path: dir, Watch: []string{"tasks.db", "tasks.db/child"}}},
		{"repo ignores watch", config.Tracker{Type: "repo", Path: dir, Watch: []string{"tasks.db"}}},
		{"github-project ignores watch", config.Tracker{Type: "github-project", Path: dir, Watch: []string{"tasks.db"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, ok := storeFingerprint(tc.tr); ok {
				t.Error("store must be polled")
			}
		})
	}
}
