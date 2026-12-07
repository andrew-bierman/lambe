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
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/stateapi"
)

func TestGlobalKeepsQueuesSeparateAcrossInstances(t *testing.T) {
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
