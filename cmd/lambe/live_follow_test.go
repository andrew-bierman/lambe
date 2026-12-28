package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

// followUntil collects follow output and ends the follow at a marker.
type followUntil struct {
	text   strings.Builder
	marker string
}

var errFollowDone = errors.New("marker seen")

func (f *followUntil) Write(p []byte) (int, error) {
	f.text.Write(p)
	if strings.Contains(string(p), f.marker) {
		return len(p), errFollowDone
	}
	return len(p), nil
}

func writeFollowSnapshot(t *testing.T, path string, runs ...daemon.LiveRun) {
	t.Helper()
	body, err := json.Marshal(daemon.LiveSnapshot{Runs: runs})
	if err != nil {
		t.Error(err)
		return
	}
	if err := os.WriteFile(path+".tmp", body, 0o600); err != nil {
		t.Error(err)
		return
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Error(err)
	}
}

func followRun(attempt int, total int64, tail string) daemon.LiveRun {
	return daemon.LiveRun{Progress: symphony.Progress{IssueID: "T-1", Phase: "running", Attempt: attempt}, Tail: tail, TailBytes: total}
}

// TestFollowReportsAStoppedDaemonOnce covers following a stopped daemon that
// has no runs to show.
func TestFollowReportsAStoppedDaemonOnce(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "live.json")
	writeFollowSnapshot(t, path)
	timer := time.AfterFunc(2500*time.Millisecond, func() { writeFollowSnapshot(t, path, followRun(1, 7, "MARKER\n")) })
	defer timer.Stop()
	out := &followUntil{marker: "MARKER"}
	if err := runLogsFollow(path, 0, "", true, false, false, out); !errors.Is(err, errFollowDone) {
		t.Fatal(err)
	}
	if n := strings.Count(out.text.String(), "Daemon stopped"); n != 1 {
		t.Fatalf("stopped notice printed %d times:\n%s", n, out.text.String())
	}
}

// TestNewOutputAcrossRestarts covers the byte counter restarting at zero
// between two polls, with a new attempt or a new daemon.
func TestNewOutputAcrossRestarts(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", 2000)
	for _, tc := range []struct {
		name     string
		old, run daemon.LiveRun
		want     string
	}{
		{"same stream", followRun(1, 4, "one\n"), followRun(1, 8, "one\ntwo\n"), "two\n"},
		{"phase change only", followRun(1, 4, "one\n"), followRun(1, 4, "one\n"), ""},
		{"longer new attempt", followRun(1, 4, "one\n"), followRun(2, 15, "fresh first\nend"), "fresh first\nend"},
		{"equally long new attempt", followRun(1, 4, "one\n"), followRun(2, 4, "two\n"), "two\n"},
		{"tail cut inside a character", followRun(1, 4000, long), followRun(1, 4004, "\uFFFD"+long[4:]+"new\n"), "new\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := newOutput(tc.old, tc.run); got != tc.want {
				t.Fatalf("newOutput = %q, want %q", got, tc.want)
			}
		})
	}
}
