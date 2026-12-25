package symphony

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/tracker"
)

func TestCheckpointHostValidation(t *testing.T) {
	t.Parallel()
	const key = "i-1"
	tests := []struct {
		name      string
		host      string
		placed    bool
		workspace string
		ok        bool
	}{
		{"local without a workspace", "", false, "", true},
		{"local outside the root", "", true, "/elsewhere/i-1", false},
		{"remote", "mini", true, "/Users/me/work/i-1", true},
		{"remote before its workspace is known", "mini", true, "", true},
		{"remote never placed", "mini", false, "", false},
		{"remote relative", "mini", true, "work/i-1", false},
		{"remote dot segments", "mini", true, "/work/../i-1", false},
		{"remote for another issue", "mini", true, "/work/i-2", false},
		{"host with whitespace", "mi ni", true, "/work/i-1", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "work")
			l := f.loop.Loop
			l.CheckpointDir = filepath.Join(f.dir, "sessions")
			s := &session{issue: tracker.Issue{ID: key}, wf: f.loader.Current(), key: key, attempt: 1, host: tt.host, placed: tt.placed, started: true, workspace: tt.workspace}
			if err := l.saveCheckpoint(s, checkpointRetry, nil); err != nil {
				t.Fatal(err)
			}
			saved, err := l.readCheckpoint(l.checkpointPath(key))
			if (err == nil) != tt.ok {
				t.Fatalf("readCheckpoint error = %v, want ok = %v", err, tt.ok)
			}
			if got := checkpointSession(saved); tt.ok && (got.host != tt.host || got.placed != tt.placed || !got.started) {
				t.Fatalf("placement lost: %+v", got)
			}
		})
	}
}

func TestCheckpointWithoutHostFieldsIsStartedLocalWork(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "work")
	l := f.loop.Loop
	l.CheckpointDir = filepath.Join(f.dir, "sessions")
	s := &session{issue: tracker.Issue{ID: "i-1"}, wf: f.loader.Current(), key: "i-1", attempt: 2, workspace: f.workspaceDir("i-1")}
	if err := l.saveCheckpoint(s, checkpointRetry, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(l.checkpointPath("i-1"))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"host"`, `"placed"`, `"started"`} {
		if strings.Contains(string(data), field) {
			t.Fatalf("test needs a checkpoint without %s", field)
		}
	}
	saved, err := l.readCheckpoint(l.checkpointPath("i-1"))
	if err != nil {
		t.Fatal(err)
	}
	if got := checkpointSession(saved); got.host != LocalHost || !got.placed || !got.started {
		t.Fatalf("old checkpoint = %+v", got)
	}
}

// refusingPool fails the test if the loop consults it.
type refusingPool struct {
	HostPool
	t *testing.T
}

func (p refusingPool) Reserve(HostRequest) (string, error) {
	p.t.Error("the Symphony profile consulted the host pool")
	return "", errors.New("unexpected")
}

func TestSymphonyProfileStaysLocal(t *testing.T) {
	t.Parallel()
	l := &Loop{SymphonyProfile: true, Hosts: refusingPool{t: t}}
	if host, err := l.reserve(&session{}, tracker.Issue{}); host != LocalHost || err != nil {
		t.Fatalf("reserve = %q, %v", host, err)
	}
	l.releaseHost("i-1") // must not reach the embedded nil pool
}

func TestProgressOmitsLocalHost(t *testing.T) {
	t.Parallel()
	for host, want := range map[string]bool{LocalHost: false, "mini": true} {
		data, err := json.Marshal(Progress{IssueID: "i-1", Host: host})
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(data), `"Host"`); got != want {
			t.Errorf("host %q encoded as %s", host, data)
		}
	}
}
