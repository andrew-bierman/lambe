package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/daemon"
)

func TestReadTUISnapshot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, payload, wantError string
		wantRuns, wantHistory    int
		alive                    bool
	}{
		{name: "live export", payload: `{"Runs":[{"IssueID":"test-1"}],"History":[],"Alive":true}`, wantRuns: 1, alive: true},
		{name: "stopped export", payload: `{"Runs":null,"History":[{"IssueID":"test-1"}],"Alive":false}`, wantHistory: 1},
		{name: "missing alive defaults to active rows", payload: `{"Runs":[]}`, alive: true},
		{name: "wrong shape", payload: `{"issue":"test-1"}`, wantError: "must contain Runs or History"},
		{name: "invalid rows", payload: `{"Runs":{}}`, wantError: "expected an array"},
		{name: "bad row", payload: `{"Runs":[null]}`, wantError: "must have an IssueID"},
		{name: "extra document", payload: `{"Runs":[]} {}`, wantError: "decode snapshot"},
		{name: "oversize input", payload: strings.Repeat(" ", maxTUISnapshotBytes+1), wantError: "larger than 4 MiB"},
		{name: "too many rows", payload: `{"Runs":[` + strings.Repeat(`{"IssueID":"test-1"},`, maxTUISnapshotRuns-1) + `{"IssueID":"test-2"}],"History":[{"IssueID":"test-3"}]}`, wantError: "exceeds 1000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, alive, err := readTUISnapshot(strings.NewReader(tc.payload))
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("error = %v, want %q", err, tc.wantError)
				}
				return
			}
			if err != nil || alive != tc.alive || len(snapshot.Runs) != tc.wantRuns || len(snapshot.History) != tc.wantHistory {
				t.Fatalf("got %+v, alive %v, error %v", snapshot, alive, err)
			}
		})
	}
}

func TestTUISnapshotKeepsTheLoopLimits(t *testing.T) {
	t.Parallel()
	want := daemon.LoopLimits{Late: 10 * time.Minute, Stuck: 11 * time.Minute}
	data, err := json.Marshal(liveJSON{LiveSnapshot: daemon.LiveSnapshot{Runs: []daemon.LiveRun{}, LoopLimits: want}, Alive: true})
	if err != nil {
		t.Fatal(err)
	}
	snap, _, err := readTUISnapshot(bytes.NewReader(data))
	if err != nil || snap.LoopLimits != want {
		t.Fatalf("limits = %+v, error %v, want %+v", snap.LoopLimits, err, want)
	}
}

func TestTUISnapshotCLIUsesProvidedInputAndDemoFixture(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	if err := runLive([]string{"--snapshot", "-"}, true, strings.NewReader("bad JSON"), &out); err == nil || !strings.Contains(err.Error(), "decode snapshot") {
		t.Fatalf("stdin mode error = %v", err)
	}
	if err := runLive([]string{"--snapshot", "-", "--config", "unused.yaml"}, true, strings.NewReader(""), &out); err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("incompatible flags error = %v", err)
	}
	if err := runLive([]string{"--demo"}, true, strings.NewReader(""), &out); err != nil || !strings.Contains(out.String(), snapshotDemoCommand) {
		t.Fatalf("demo output = %q, error = %v", out.String(), err)
	}
	fixture, err := os.Open("../../examples/demo/snapshot.json")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fixture.Close() }()
	snap, alive, err := readTUISnapshot(fixture)
	if err != nil || !alive || len(snap.Runs) < 3 || len(snap.History) == 0 {
		t.Fatalf("sample should include active and historical runs: %+v, alive %v, error %v", snap, alive, err)
	}
}
