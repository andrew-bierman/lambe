package tracker

import (
	"os"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/proc"
)

// writeExecutable writes a script fixture and makes it executable. It holds
// the fork lock on Unix so no parallel test can fork while the write
// descriptor is open; a child that inherited it would make exec of the fresh
// file fail with ETXTBSY ("text file busy") on Linux.
func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	var err error
	proc.WithForkLock(func() {
		err = os.WriteFile(path, []byte(content), 0o700) // #nosec G306 -- private executable test fixture.
	})
	if err != nil {
		t.Fatal(err)
	}
}

// WriteExecutable is writeExecutable for the external test package.
var WriteExecutable = writeExecutable

// SetReadClock replaces the clock that paces board reads.
func SetReadClock(p *GitHubProject, now func() time.Time) { p.pace.now = now }

// SetTargetedFrom sets the board size from which lookups read items alone.
func SetTargetedFrom(p *GitHubProject, items int) { p.pace.targetFrom = items }
