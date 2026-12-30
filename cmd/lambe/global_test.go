package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/hostqueue"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/stateapi"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

func TestGlobalKeepsQueuesSeparateAcrossInstances(t *testing.T) {
	t.Parallel()
	const secret = "fixture-only-bearer"
	dirs := []string{t.TempDir(), t.TempDir()}
	for i, name := range []string{"alpha", "bravo"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/api/v1/queue" ||
				r.Header.Get("Authorization") != "Bearer "+secret {
				http.Error(w, "unexpected request", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(httpstate.QueueResponse{
				SchemaVersion: 1,
				Daemon:        httpstate.DaemonDTO{Machine: name},
				Rows:          []httpstate.QueueRowDTO{{ID: "TASK-1", Title: name}},
			})
		}))
		t.Cleanup(server.Close)
		err := daemon.WriteStateAPIDescriptor(filepath.Join(stateapi.LiveDir(dirs[i]), "stateapi-"+name+".json"), daemon.StateAPIDescriptor{
			SchemaVersion: 1, Instance: name, Addr: server.Listener.Addr().String(), BearerToken: secret,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dirs[0], alias); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := runGlobal([]string{"--json", "--state-dir", dirs[0], "--state-dir", dirs[1], "--state-dir", alias}, &out); err != nil {
		t.Fatal(err)
	}
	var queues []globalQueue
	if err := json.Unmarshal(out.Bytes(), &queues); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), secret) || len(queues) != 2 {
		t.Fatalf("unexpected global queue output: %s", out.String())
	}
	for i, want := range []string{"alpha", "bravo"} {
		q := queues[i]
		canonical, err := filepath.EvalSymlinks(dirs[i])
		if err != nil {
			t.Fatal(err)
		}
		if q.StateDir != canonical || q.Instance != want || q.Machine != want || len(q.Rows) != 1 || q.Rows[0].ID != "TASK-1" {
			t.Fatalf("queue %d = %+v", i, q)
		}
	}
}

func TestGlobalCombinesLiveRunsAndQueueReadiness(t *testing.T) {
	t.Parallel()
	const (
		withAPI   = "lambe-aaaaaaaaaaaa"
		without   = "lambe"
		broken    = "lambe-bbbbbbbbbbbb"
		stale     = "lambe-cccccccccccc"
		symlink   = "lambe-dddddddddddd"
		secret    = "fixture-only-bearer"
		agentTail = "private agent output"
		workspace = "/private/workspace"
		activeID  = "TASK-1\x07"
	)
	pid := os.Getpid()
	identity, err := proc.ProcessIdentity(pid)
	if err != nil || identity == "" {
		t.Skip("process identity unavailable")
	}
	dir := t.TempDir()
	live := stateapi.LiveDir(dir)
	if err := os.MkdirAll(live, 0o700); err != nil {
		t.Fatal(err)
	}
	active := daemon.LiveRun{
		Progress: symphony.Progress{IssueID: activeID, Phase: "running", Title: "Road\x07\nmap", Attempt: 2, Workflow: "alpha", Workspace: workspace},
		Tail:     agentTail,
	}
	writeSnapshot := func(instance, processIdentity string, runs ...daemon.LiveRun) {
		t.Helper()
		body, err := json.Marshal(daemon.LiveSnapshot{PID: pid, Identity: processIdentity, Runs: runs})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(live, instance+".json"), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeSnapshot(withAPI, identity, active, daemon.LiveRun{Progress: symphony.Progress{IssueID: "DONE-1", Phase: "stopped: successful"}})
	writeSnapshot(without, identity, active)
	writeSnapshot(broken, identity, active)
	writeSnapshot(stale, "different incarnation", active)
	if err := os.Symlink(filepath.Join(live, without+".json"), filepath.Join(live, symlink+".json")); err != nil {
		t.Fatal(err)
	}
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/state" && r.Header.Get("Authorization") == "Bearer "+secret {
			_ = json.NewEncoder(w).Encode(httpstate.SnapshotResponse{
				NeedsHuman: []httpstate.NeedsHumanDTO{{Issue: "TASK-9", Title: "Par\x07ked", Reason: "wrong branch", Since: "2026-12-29T10:00:00Z"}},
			})
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/queue" || r.Header.Get("Authorization") != "Bearer "+secret {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(httpstate.QueueResponse{
			SchemaVersion: 1,
			Daemon:        httpstate.DaemonDTO{Machine: "local"},
			Rows: []httpstate.QueueRowDTO{
				{ID: activeID, Title: "stale readiness"},
				{ID: "TASK-1", Title: "distinct opaque task"},
				{ID: "TASK-2", Title: "waiting"},
				{ID: "TASK-3", Title: "blocked", Blocked: true},
			},
		})
	}))
	t.Cleanup(healthy.Close)
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(unavailable.Close)
	for instance, server := range map[string]*httptest.Server{withAPI: healthy, broken: unavailable} {
		err := daemon.WriteStateAPIDescriptor(filepath.Join(live, "stateapi-"+instance+".json"), daemon.StateAPIDescriptor{
			SchemaVersion: 1, Instance: instance, Addr: server.Listener.Addr().String(), BearerToken: secret,
			PID: pid, Identity: identity,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := runGlobal([]string{"--json", "--state-dir", dir}, &out); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{secret, workspace, agentTail, "DONE-1", stale, symlink} {
		if strings.Contains(out.String(), text) {
			t.Fatalf("unexpected %q in %s", text, out.String())
		}
	}
	var queues []globalQueue
	if err := json.Unmarshal(out.Bytes(), &queues); err != nil {
		t.Fatal(err)
	}
	byInstance := make(map[string]globalQueue)
	for _, q := range queues {
		byInstance[q.Instance] = q
		if len(q.Runs) != 1 || q.Runs[0].ID != activeID || q.Runs[0].Title != "Road map" || q.Runs[0].Phase != "running" || q.Runs[0].Attempt != 2 || q.Runs[0].Workflow != "alpha" {
			t.Fatalf("unexpected active work for %s: %+v", q.Instance, q.Runs)
		}
	}
	if len(queues) != 3 || len(byInstance) != len(queues) {
		t.Fatalf("unexpected instance rows: %+v", queues)
	}
	if q := byInstance[withAPI]; len(q.Rows) != 4 || q.Error != "" || q.Machine != "local" {
		t.Fatalf("healthy instance lost its readiness: %+v", q)
	}
	wantParked := hostqueue.NeedsHuman{ID: "TASK-9", Title: "Parked", Reason: "wrong branch", Since: "2026-12-29T10:00:00Z"}
	if got := byInstance[withAPI].NeedsHuman; len(got) != 1 || got[0] != wantParked {
		t.Fatalf("needs_human = %+v, want %+v", got, wantParked)
	}
	if q := byInstance[without]; len(q.Rows) != 0 || !strings.Contains(q.Error, "requires a live state API") {
		t.Fatalf("API-off instance did not report partial coverage: %+v", q)
	}
	if q := byInstance[broken]; len(q.Rows) != 0 || q.Error != "could not read queue" {
		t.Fatalf("unavailable API did not retain active work: %+v", q)
	}
	out.Reset()
	if err := runGlobal([]string{"--state-dir", dir}, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "stale readiness") || strings.Count(out.String(), "Road map") != 3 ||
		!strings.Contains(out.String(), "TASK-2") || !strings.Contains(out.String(), "TASK-3") ||
		!strings.Contains(out.String(), "distinct opaque task") || strings.ContainsRune(out.String(), '\a') {
		t.Fatalf("unexpected combined table: %s", out.String())
	}
}
