package stateapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/httpstate"
)

func TestParsePeerSpec(t *testing.T) {
	cases := []struct {
		spec     string
		wantName string
		wantURL  string
		wantErr  bool
	}{
		{spec: "http://nzxt:8080", wantURL: "http://nzxt:8080"},
		{spec: "nzxt=http://100.64.0.1:8080", wantName: "nzxt", wantURL: "http://100.64.0.1:8080"},
		{spec: "macmini=https://macmini.tailnet.ts.net/lambe", wantName: "macmini", wantURL: "https://macmini.tailnet.ts.net/lambe"},
		{spec: "", wantErr: true},
		{spec: "=http://nzxt:8080", wantErr: true},
		{spec: "ftp://nzxt:8080", wantErr: true},
		{spec: "nzxt:8080", wantErr: true},
	}
	for _, tc := range cases {
		got, err := ParsePeerSpec(tc.spec)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParsePeerSpec(%q) succeeded (%+v), want error", tc.spec, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParsePeerSpec(%q) unexpected error: %v", tc.spec, err)
			continue
		}
		if got.Name != tc.wantName || got.URL != tc.wantURL {
			t.Errorf("ParsePeerSpec(%q) = %+v, want name=%q url=%q", tc.spec, got, tc.wantName, tc.wantURL)
		}
	}
}

func TestPeerStatusURL(t *testing.T) {
	cases := map[string]string{
		"http://nzxt:8080":               "http://nzxt:8080/api/v1/status",
		"http://nzxt:8080/":              "http://nzxt:8080/api/v1/status",
		"https://macmini.ts.net/sub":     "https://macmini.ts.net/sub/api/v1/status",
		"http://nzxt:8080/api/v1/status": "http://nzxt:8080/api/v1/status",
	}
	for in, want := range cases {
		got, err := PeerStatusURL(in)
		if err != nil || got != want {
			t.Errorf("PeerStatusURL(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
}

func TestQueryPeersHandlesHealthyTimeoutOfflineAndAuth(t *testing.T) {
	const secret = "peer-secret-token"
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/status" || r.Header.Get("Authorization") != "Bearer "+secret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(httpstate.StatusResponse{
			SchemaVersion: httpstate.SchemaVersion,
			Daemon:        httpstate.DaemonDTO{Machine: "nzxt"},
			Runs:          []httpstate.RunDTO{{Issue: "NZXT-1", State: "running", Phase: "running", Attempt: 1}},
			Rows:          []httpstate.QueueRowDTO{{ID: "NZXT-2", Title: "Queued on nzxt"}},
		})
	}))
	t.Cleanup(healthy.Close)

	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(500 * time.Millisecond):
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(slow.Close)

	unauth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"schema_version":1,"error":"unauthorized","message":"missing or invalid bearer token"}`))
	}))
	t.Cleanup(unauth.Close)

	badJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"schema_version":99}`))
	}))
	t.Cleanup(badJSON.Close)

	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL
	closed.Close()

	peers := []Peer{
		{Name: "nzxt", URL: healthy.URL, Token: secret},
		{Name: "nucbox", URL: slow.URL},
		{Name: "macmini", URL: closedURL},
		{Name: "authfail", URL: unauth.URL, Token: secret},
		{Name: "badver", URL: badJSON.URL},
	}

	results := QueryPeers(context.Background(), peers, 60*time.Millisecond)
	if len(results) != len(peers) {
		t.Fatalf("got %d results, want %d", len(results), len(peers))
	}

	if results[0].Err != nil || results[0].Status.Daemon.Machine != "nzxt" || len(results[0].Status.Runs) != 1 || len(results[0].Status.Rows) != 1 {
		t.Fatalf("healthy peer failed: %+v", results[0])
	}
	if results[1].Err == nil || results[1].Kind != "timeout" {
		t.Fatalf("slow peer = (%v, %q), want timeout", results[1].Err, results[1].Kind)
	}
	if results[2].Err == nil || results[2].Kind != "offline" {
		t.Fatalf("closed peer = (%v, %q), want offline", results[2].Err, results[2].Kind)
	}
	if results[3].Err == nil || results[3].Kind != "unauthorized" || strings.Contains(results[3].Err.Error(), secret) {
		t.Fatalf("unauth peer = (%v, %q), want unauthorized without leaking token", results[3].Err, results[3].Kind)
	}
	if results[4].Err == nil || results[4].Kind != "incompatible" {
		t.Fatalf("badver peer = (%v, %q), want incompatible", results[4].Err, results[4].Kind)
	}
}
