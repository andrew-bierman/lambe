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
	"time"

	"github.com/andrew-bierman/lambe/internal/httpstate"
)

func TestGlobalWithCLIPeersTableAndJSON(t *testing.T) {
	const token = "peer-secret-only"
	stateDir := t.TempDir()
	t.Setenv("LAMBE_STATE_DIR", stateDir)
	writeLiveRun(t, stateDir, "LOCAL-1")

	nzxt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/status" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(httpstate.StatusResponse{
			SchemaVersion: httpstate.SchemaVersion,
			Daemon:        httpstate.DaemonDTO{Machine: "nzxt"},
			Runs:          []httpstate.RunDTO{{Issue: "NZXT-1", Identifier: "Build on nzxt", State: "running", Phase: "running", Attempt: 1}},
			Rows:          []httpstate.QueueRowDTO{{ID: "NZXT-2", Title: "Ready on nzxt"}},
		})
	}))
	t.Cleanup(nzxt.Close)

	nucbox := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(300 * time.Millisecond):
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(nucbox.Close)

	macmini := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	macminiURL := macmini.URL
	macmini.Close()

	var jsonOut bytes.Buffer
	err := runGlobalWith([]string{
		"--json",
		"--timeout", "50ms",
		"--peer", "nzxt=" + nzxt.URL,
		"--peer", "nucbox=" + nucbox.URL,
		"--peer", "macmini=" + macminiURL,
	}, &jsonOut, noDial(t))
	if err != nil {
		t.Fatalf("runGlobalWith --json failed: %v", err)
	}
	if strings.Contains(jsonOut.String(), token) {
		t.Fatalf("JSON output leaked token")
	}

	var queues []globalQueue
	if err := json.Unmarshal(jsonOut.Bytes(), &queues); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, jsonOut.String())
	}
	if len(queues) != 4 {
		t.Fatalf("got %d queues, want 4 (1 local + 3 peers): %+v", len(queues), queues)
	}
	if queues[1].Host != "nzxt" || queues[1].Error != "" || len(queues[1].Runs) != 1 || len(queues[1].Rows) != 1 {
		t.Fatalf("nzxt queue = %+v", queues[1])
	}
	if queues[2].Host != "nucbox" || queues[2].ErrorKind != "timeout" || queues[2].Error == "" {
		t.Fatalf("nucbox queue = %+v", queues[2])
	}
	if queues[3].Host != "macmini" || queues[3].ErrorKind != "offline" || queues[3].Error == "" {
		t.Fatalf("macmini queue = %+v", queues[3])
	}

	var tableOut bytes.Buffer
	err = runGlobalWith([]string{
		"--timeout", "50ms",
		"--peer", "nzxt=" + nzxt.URL,
		"--peer", "nucbox=" + nucbox.URL,
		"--peer", "macmini=" + macminiURL,
	}, &tableOut, noDial(t))
	if err != nil {
		t.Fatalf("runGlobalWith table failed: %v", err)
	}
	table := tableOut.String()
	for _, want := range []string{"LOCAL-1", "nzxt", "NZXT-1", "NZXT-2", "nucbox", "macmini", "unavailable"} {
		if !strings.Contains(table, want) {
			t.Fatalf("table missing %q:\n%s", want, table)
		}
	}
}

func TestGlobalConfiguredPeersWithConfigLocalOverride(t *testing.T) {
	const secret = "local-override-secret"
	stateDir := t.TempDir()
	t.Setenv("LAMBE_STATE_DIR", stateDir)

	peerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/status" || r.Header.Get("Authorization") != "Bearer "+secret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(httpstate.StatusResponse{
			SchemaVersion: httpstate.SchemaVersion,
			Daemon:        httpstate.DaemonDTO{Machine: "macmini"},
			Rows:          []httpstate.QueueRowDTO{{ID: "MINI-1", Title: "From config.local.yaml"}},
		})
	}))
	t.Cleanup(peerSrv.Close)

	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	localPath := filepath.Join(cfgDir, "config.local.yaml")
	if err := os.WriteFile(cfgPath, []byte("global:\n  peers:\n    - name: stale\n      url: http://127.0.0.1:1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localPath, []byte("global:\n  peers:\n    - name: macmini\n      url: "+peerSrv.URL+"\n      token: "+secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runGlobalWith([]string{"--json", "--config", cfgPath}, &out, noDial(t)); err != nil {
		t.Fatalf("runGlobalWith failed: %v", err)
	}
	if strings.Contains(out.String(), secret) {
		t.Fatalf("output leaked secret token")
	}
	var queues []globalQueue
	if err := json.Unmarshal(out.Bytes(), &queues); err != nil {
		t.Fatal(err)
	}
	if len(queues) != 1 || queues[0].Host != "macmini" || len(queues[0].Rows) != 1 || queues[0].Rows[0].ID != "MINI-1" {
		t.Fatalf("unexpected queues: %+v", queues)
	}
}

func TestGlobalRejectsPeerWithProject(t *testing.T) {
	var out bytes.Buffer
	err := runGlobalWith([]string{"--project", "--peer", "http://nzxt:8080"}, &out, noDial(t))
	if err == nil || !strings.Contains(err.Error(), "--project") {
		t.Fatalf("got %v, want --project conflict error", err)
	}
}
