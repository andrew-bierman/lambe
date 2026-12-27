package httpstate

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestStatusRoute(t *testing.T) {
	src := &fakeSource{
		identity: Daemon{PID: 42, Machine: "nzxt", Version: "v1.0.0"},
		snapshot: Snapshot{
			Runs: []Run{{Issue: "T-1", Attempt: 1, State: "running", Phase: "running"}},
		},
		queue: Queue{
			AsOf: time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC),
			Rows: []QueueRow{{ID: "T-2", Title: "Ready task"}},
		},
	}
	srv := New(src, mustListen(t))
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	go func() { _ = srv.Start() }()
	base := "http://" + srv.Addr().String()

	var got StatusResponse
	if err := getJSON(t, base+"/api/v1/status", &got); err != nil {
		t.Fatalf("GET /api/v1/status: %v", err)
	}
	if got.SchemaVersion != SchemaVersion || got.Daemon.Machine != "nzxt" {
		t.Fatalf("unexpected status header: %+v", got)
	}
	if len(got.Runs) != 1 || got.Runs[0].Issue != "T-1" {
		t.Fatalf("runs = %+v, want T-1", got.Runs)
	}
	if len(got.Rows) != 1 || got.Rows[0].ID != "T-2" {
		t.Fatalf("rows = %+v, want T-2", got.Rows)
	}

	resp, err := http.Post(base+"/api/v1/status", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/v1/status = %d, want 405", resp.StatusCode)
	}
}
