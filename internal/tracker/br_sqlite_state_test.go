package tracker_test

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

func brSQLite(t *testing.T) (*tracker.Command, string) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	script, err := filepath.Abs("../../adapters/br-sqlite/lambe-br-sqlite")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	c, err := tracker.NewCommand([]string{script}, dir, "lambe@test")
	if err != nil {
		t.Fatal(err)
	}
	return c, filepath.Join(dir, ".beads", "beads.db")
}

// TestBrSQLiteKeepsTheAgentOfAResumedAttempt follows the loop, which records
// an attempt again, without a process group, each time a worker resumes it.
// Losing the group would let crash recovery leave a live agent running beside
// its replacement.
func TestBrSQLiteKeepsTheAgentOfAResumedAttempt(t *testing.T) {
	t.Parallel()
	c, _ := brSQLite(t)
	want := tracker.Attempt{SessionID: "s", Number: 1, PGID: 4242, ProcessIdentity: "linux:boot:1"}
	for _, a := range []tracker.Attempt{{SessionID: "s", Number: 1}, want, {SessionID: "s", Number: 1}} {
		if err := c.PutAttempt(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
	got, err := c.Attempts(t.Context(), "s")
	if err != nil || len(got) != 1 || got[0] != want {
		t.Fatalf("attempts = %+v, %v, want %+v", got, err, want)
	}
	want.PGID, want.ProcessIdentity = 5353, "linux:boot:2"
	if err := c.PutAttempt(t.Context(), want); err != nil {
		t.Fatal(err)
	}
	if got, err := c.Attempts(t.Context(), "s"); err != nil || got[0] != want {
		t.Fatalf("attempts after a new agent = %+v, %v, want %+v", got, err, want)
	}
}
