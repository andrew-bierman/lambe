package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

// TestOpenTrackerHonorsReadOnly pins the config-to-tracker wiring: a
// read_only github-project opened through the daemon refuses its first
// mutation before running gh.
func TestOpenTrackerHonorsReadOnly(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
echo "$*" >> '` + calls + `'
case "$1 $2" in
  "issue create") echo 'https://github.com/andrew-bierman/lambe/issues/9' ;;
  "project item-add") echo '{}' ;;
  *) echo "unexpected fake gh: $*" >&2; exit 2 ;;
esac
`
	gh := filepath.Join(dir, "gh")
	if err := os.WriteFile(gh, []byte(script), 0o700); err != nil { // #nosec G306 -- private test fixture executable
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	tr := config.Tracker{
		Name: "hq", Type: "github-project", Path: dir,
		Owner: "andrew-bierman", ProjectNumber: 5, Repo: "andrew-bierman/lambe",
		ReadOnly: true,
	}
	store, err := OpenTracker(tr, "", "lambe@test")
	if err != nil {
		t.Fatalf("OpenTracker: %v", err)
	}
	if _, err := store.CreateTask(context.Background(), "new work", nil); !errors.Is(err, tracker.ErrReadOnly) {
		t.Fatalf("CreateTask err = %v, want ErrReadOnly", err)
	}
	data, err := os.ReadFile(calls) // #nosec G304 -- temp test log
	if err == nil && strings.Contains(string(data), "issue create") {
		t.Fatalf("read-only tracker ran a mutating gh command:\n%s", data)
	}
}
