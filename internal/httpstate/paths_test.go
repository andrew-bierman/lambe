package httpstate

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// rawRequest sends one request line exactly as written and returns the
// response; an http.Client would normalize the path and follow redirects.
func rawRequest(t *testing.T, addr, line string) (status int, header http.Header, body []byte) {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := fmt.Fprintf(conn, "%s HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer tok\r\nConnection: close\r\n\r\n", line); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if body, err = io.ReadAll(resp.Body); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, body
}

// TestPathsAsSent covers escaped and non-canonical paths on a real listener:
// every answer is the JSON envelope, never a net/http redirect page, and an
// escaped slash stays inside the issue identifier.
func TestPathsAsSent(t *testing.T) {
	src := &fakeSource{issueID: "TEAM//7", issueOK: true, issue: IssueState{State: "running"}}
	srv := startStallServer(t, src)
	const reads, writes = "GET, HEAD", "POST"
	for _, tc := range []struct {
		line   string
		status int
		allow  string
	}{
		{"GET /api/v1/TEAM%2F%2F7", http.StatusOK, ""},
		{"POST /api/v1/TEAM%2F%2F7", http.StatusMethodNotAllowed, reads},
		{"DELETE /api/v1/TEAM%2F%2F7", http.StatusMethodNotAllowed, reads},
		{"GET /api/v1/other%2F7", http.StatusNotFound, ""},
		{"GET /api/v1/TEAM/7", http.StatusNotFound, ""},
		{"GET /api/v1//state", http.StatusNotFound, ""},
		{"GET //api/v1/state", http.StatusNotFound, ""},
		{"GET /api/v1/x/../state", http.StatusNotFound, ""},
		{"POST /api/v1//refresh", http.StatusNotFound, ""},
		{"GET /api/v1/..", http.StatusNotFound, ""},
		{"GET /api/v1/state/", http.StatusNotFound, ""},
		{"DELETE /api/v1/refres%68", http.StatusMethodNotAllowed, writes},
		{"GET /api/v1/claims/releas%65", http.StatusMethodNotAllowed, writes},
		{"GET /api/v1/runs/spaw%6E", http.StatusMethodNotAllowed, writes},
		{"GET /api/v1/runs/cance%6C", http.StatusMethodNotAllowed, writes},
		{"GET /api/v1/claims%2Frelease", http.StatusNotFound, ""},
		{"POST /api/v1/claims%2Frelease", http.StatusMethodNotAllowed, reads},
	} {
		status, header, body := rawRequest(t, srv.Addr().String(), tc.line)
		if status != tc.status || header.Get("Allow") != tc.allow || header.Get("Content-Type") != "application/json" {
			t.Errorf("%s = %d Allow %q Content-Type %q, want %d Allow %q as JSON", tc.line, status, header.Get("Allow"), header.Get("Content-Type"), tc.status, tc.allow)
		}
		var envelope struct {
			SchemaVersion int `json:"schema_version"`
		}
		if err := json.Unmarshal(body, &envelope); err != nil || envelope.SchemaVersion != SchemaVersion {
			t.Errorf("%s body = %q (%v), want a schema version %d document", tc.line, body, err, SchemaVersion)
		}
	}
	if n := src.refreshes.Load(); n != 0 {
		t.Errorf("a non-canonical path requested %d refreshes", n)
	}
}
