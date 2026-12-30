package httpstate

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newAuthedServer starts a real Server with its mux wrapped in BearerAuth
// for the given token and bound host — the exact composition the daemon
// installs — so middleware tests drive the assembled handler, not a
// re-factored copy of it.
func newAuthedServer(t *testing.T, token, host string) (*fakeSource, string) {
	t.Helper()
	src := &fakeSource{
		snapshot: testSnapshot(),
		issue:    IssueState{State: "running", Attempt: 1},
		issueID:  "T-1",
		issueOK:  true,
	}
	srv := New(src, mustListen(t))
	srv.Wrap(BearerAuth(token, host))
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	go func() { _ = srv.Start() }()
	return src, "http://" + srv.Addr().String()
}

// authRequest performs one request with an optional bearer token and an
// optional Host override; empty values mean "absent".
func authRequest(t *testing.T, method, url, token, host string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, nil)
	if err != nil {
		t.Fatalf("build %s %s: %v", method, url, err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if host != "" {
		req.Host = host
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func decodeEnvelope(t *testing.T, resp *http.Response) ErrorResponse {
	t.Helper()
	var got ErrorResponse
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode envelope %q: %v", body, err)
	}
	return got
}

// TestBearerAuthGuardsEveryRoute pins the no-exception contract: without a
// valid token every route — the three §13.7 routes, the refresh POST, the
// not-yet-served queue/history reads, and unknown paths — answers the same
// 401 envelope before any route handler runs.
func TestBearerAuthGuardsEveryRoute(t *testing.T) {
	_, base := newAuthedServer(t, "correct-token", "127.0.0.1")
	routes := []struct{ method, path string }{
		{"GET", "/api/v1/state"},
		{"GET", "/api/v1/T-1"},
		{"POST", "/api/v1/refresh"},
		{"GET", "/api/v1/queue"},
		{"GET", "/api/v1/history"},
		{"GET", "/api/v1/not-a-route"},
		{"PUT", "/api/v1/state"},
	}
	for _, rt := range routes {
		for name, token := range map[string]string{"missing": "", "wrong": "not-the-token"} {
			resp := authRequest(t, rt.method, base+rt.path, token, "")
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s %s with %s token: status %d, want 401", rt.method, rt.path, name, resp.StatusCode)
			}
			got := decodeEnvelope(t, resp)
			if got.SchemaVersion != SchemaVersion || got.Error != "unauthorized" || got.Message == "" {
				t.Errorf("%s %s with %s token: unexpected envelope %+v", rt.method, rt.path, name, got)
			}
		}
	}
}

// TestBearerAuthMissingAndWrongTokensAreIndistinguishable pins the uniform
// rejection shape: byte-identical bodies and matching headers for a missing
// and a wrong token, the code-reviewed substitute for a timing test.
func TestBearerAuthMissingAndWrongTokensAreIndistinguishable(t *testing.T) {
	_, base := newAuthedServer(t, "correct-token", "127.0.0.1")
	missing := authRequest(t, "GET", base+"/api/v1/state", "", "")
	wrong := authRequest(t, "GET", base+"/api/v1/state", "not-the-token", "")

	if missing.StatusCode != wrong.StatusCode {
		t.Fatalf("status mismatch: missing %d, wrong %d", missing.StatusCode, wrong.StatusCode)
	}
	missingBody, err := io.ReadAll(missing.Body)
	if err != nil {
		t.Fatal(err)
	}
	wrongBody, err := io.ReadAll(wrong.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(missingBody, wrongBody) {
		t.Fatalf("bodies differ: missing %q, wrong %q", missingBody, wrongBody)
	}
	for _, key := range []string{"Content-Type", "Www-Authenticate"} {
		if missing.Header.Get(key) != wrong.Header.Get(key) {
			t.Errorf("header %q differs: missing %q, wrong %q", key, missing.Header.Get(key), wrong.Header.Get(key))
		}
	}
}

// TestBearerAuthAdmitsOnlyThePerStartToken pins the positive path: exactly
// the configured token passes, and each route then behaves as unguarded —
// proving the middleware wrapped the real mux rather than replacing it.
func TestBearerAuthAdmitsOnlyThePerStartToken(t *testing.T) {
	src, base := newAuthedServer(t, "correct-token", "127.0.0.1")

	resp := authRequest(t, "GET", base+"/api/v1/state", "correct-token", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("state status = %d, want 200", resp.StatusCode)
	}
	var snap SnapshotResponse
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &snap); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if snap.SchemaVersion != 1 || len(snap.Runs) != 2 {
		t.Errorf("snapshot behind middleware: schema %d runs %d", snap.SchemaVersion, len(snap.Runs))
	}

	resp = authRequest(t, "GET", base+"/api/v1/T-1", "correct-token", "")
	if resp.StatusCode != http.StatusOK {
		t.Errorf("issue status = %d, want 200", resp.StatusCode)
	}
	resp = authRequest(t, "GET", base+"/api/v1/not-a-route", "correct-token", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown route with token: status %d, want 404", resp.StatusCode)
	}
	if got := decodeEnvelope(t, resp); got.Error != "not_found" {
		t.Errorf("unknown route envelope: %+v", got)
	}

	resp = authRequest(t, "POST", base+"/api/v1/refresh", "correct-token", "")
	if resp.StatusCode != http.StatusAccepted {
		t.Errorf("refresh with token: status %d, want 202", resp.StatusCode)
	}
	if n := src.refreshes.Load(); n != 1 {
		t.Errorf("refresh called %d times, want 1", n)
	}
}

// TestBearerAuthRejectsForeignHostBeforeHandlers pins the strict Host
// check: a Host header other than the bound loopback host is rejected
// before any route handler runs, even with the correct token — the refresh
// POST included.
func TestBearerAuthRejectsForeignHostBeforeHandlers(t *testing.T) {
	src, base := newAuthedServer(t, "correct-token", "127.0.0.1")
	for _, rt := range []struct{ method, path string }{
		{"GET", "/api/v1/state"},
		{"POST", "/api/v1/refresh"},
	} {
		resp := authRequest(t, rt.method, base+rt.path, "correct-token", "evil.example.com:80")
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s with foreign host: status %d, want 403", rt.method, rt.path, resp.StatusCode)
		}
		if got := decodeEnvelope(t, resp); got.SchemaVersion != SchemaVersion || got.Error == "" {
			t.Errorf("%s %s foreign host envelope: %+v", rt.method, rt.path, got)
		}
	}
	if n := src.refreshes.Load(); n != 0 {
		t.Errorf("foreign-host requests reached the handler: %d refreshes", n)
	}
}

// TestBearerAuthNeverEmitsCORSHeaders pins the no-CORS posture: no
// Access-Control-* header may appear on any response — allowed, 401, 403,
// 404, or OPTIONS preflight alike.
func TestBearerAuthNeverEmitsCORSHeaders(t *testing.T) {
	_, base := newAuthedServer(t, "correct-token", "127.0.0.1")
	cases := []struct {
		name              string
		method, url, host string
		token             string
	}{
		{"allowed", "GET", "/api/v1/state", "", "correct-token"},
		{"missing token", "GET", "/api/v1/state", "", ""},
		{"wrong token", "GET", "/api/v1/state", "", "wrong"},
		{"foreign host", "GET", "/api/v1/state", "evil.example.com", "correct-token"},
		{"unknown route", "GET", "/api/v1/nope", "", "correct-token"},
		{"preflight unauthenticated", "OPTIONS", "/api/v1/state", "", ""},
		{"preflight authenticated", "OPTIONS", "/api/v1/state", "", "correct-token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := authRequest(t, tc.method, base+tc.url, tc.token, tc.host)
			for key := range resp.Header {
				if strings.HasPrefix(strings.ToLower(key), "access-control-") {
					t.Errorf("%s %s: response carries CORS header %q", tc.method, tc.url, key)
				}
			}
		})
	}
}

// TestBearerTokenParsing covers the Authorization header shapes: only a
// case-insensitive Bearer scheme yields credentials; everything else is a
// missing token.
func TestBearerTokenParsing(t *testing.T) {
	tests := []struct {
		name   string
		header string
		want   string
	}{
		{"canonical", "Bearer abc", "abc"},
		{"lowercase scheme", "bearer abc", "abc"},
		{"extra spaces", "  Bearer   abc  ", "abc"},
		{"empty credentials", "Bearer ", ""},
		{"wrong scheme", "Basic abc", ""},
		{"no space", "Bearerabc", ""},
		{"empty header", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := bearerToken(tt.header); got != tt.want {
				t.Errorf("bearerToken(%q) = %q, want %q", tt.header, got, tt.want)
			}
		})
	}
}

// TestBearerAuthHostMatching covers the Host comparison: same host with any
// port matches, a different host or a missing header does not, and bracketed
// IPv6 hosts compare by their address against the bound address.
func TestBearerAuthHostMatching(t *testing.T) {
	tests := []struct {
		header string
		bound  string
		want   bool
	}{
		{"127.0.0.1:9000", "127.0.0.1", true},
		{"127.0.0.1", "127.0.0.1", true},
		{"[::1]:8080", "::1", true},
		{"[::1]", "::1", true},
		{"[::1]:8080", "[::1]", true},
		{"[::1]:8080", "127.0.0.1", false},
		{"[::1]", "127.0.0.1", false},
		{"[127.0.0.1]", "127.0.0.1", false},
		{"::1:8080", "::1", false},
		{"LOCALHOST:9000", "localhost", true},
		{"localhost:9000", "127.0.0.1", false},
		{"127.0.0.1.evil.com:9000", "127.0.0.1", false},
		{"", "127.0.0.1", false},
		{"127.0.0.1", "", false},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("host=%q", tt.header), func(t *testing.T) {
			if got := hostMatches(tt.header, tt.bound); got != tt.want {
				t.Errorf("hostMatches(%q, %q) = %v, want %v", tt.header, tt.bound, got, tt.want)
			}
		})
	}
}


func TestBearerAuthIPv6LoopbackAndMissingHost(t *testing.T) {
	srcIPv6, baseIPv6 := newAuthedServer(t, "correct-token", "::1")
	for _, host := range []string{"[::1]:8080", "[::1]"} {
		resp := authRequest(t, http.MethodGet, baseIPv6+"/api/v1/state", "correct-token", host)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET state with bound ::1 and Host %q = %d, want 200", host, resp.StatusCode)
		}
	}
	for _, host := range []string{"127.0.0.1:8080", "127.0.0.1", "evil.example.com"} {
		resp := authRequest(t, http.MethodPost, baseIPv6+"/api/v1/refresh", "correct-token", host)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("POST refresh with bound ::1 and Host %q = %d, want 403", host, resp.StatusCode)
		}
		if got := decodeEnvelope(t, resp); got.Error != "bad_host" || got.SchemaVersion != SchemaVersion {
			t.Errorf("Host %q envelope = %+v", host, got)
		}
	}
	if n := srcIPv6.refreshes.Load(); n != 0 {
		t.Errorf("rejected Host requests reached handler: %d refreshes", n)
	}

	srcIPv4, baseIPv4 := newAuthedServer(t, "correct-token", "127.0.0.1")
	for _, host := range []string{"[::1]:8080", "[::1]"} {
		resp := authRequest(t, http.MethodPost, baseIPv4+"/api/v1/refresh", "correct-token", host)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("POST refresh with bound 127.0.0.1 and Host %q = %d, want 403", host, resp.StatusCode)
		}
		if got := decodeEnvelope(t, resp); got.Error != "bad_host" || got.SchemaVersion != SchemaVersion {
			t.Errorf("Host %q envelope = %+v", host, got)
		}
	}
	if n := srcIPv4.refreshes.Load(); n != 0 {
		t.Errorf("IPv6 Host against 127.0.0.1 reached handler: %d refreshes", n)
	}

	// Missing Host header on the middleware directly.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/state", nil)
	req.Host = ""
	req.Header.Set("Authorization", "Bearer correct-token")
	BearerAuth("correct-token", "127.0.0.1")(handlerFor(srcIPv4)).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("missing Host status = %d, want 403", rec.Code)
	}
	var env ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode missing-Host envelope: %v", err)
	}
	if env.SchemaVersion != SchemaVersion || env.Error != "bad_host" {
		t.Fatalf("missing-Host envelope = %+v", env)
	}

	// Missing Host header over raw HTTP/1.0 TCP request to a real Server.
	srv := New(srcIPv4, mustListen(t))
	srv.Wrap(BearerAuth("correct-token", "127.0.0.1"))
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	go func() { _ = srv.Start() }()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprint(conn, "GET /api/v1/state HTTP/1.0\r\nAuthorization: Bearer correct-token\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	rawResp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawResp.Body.Close() }()
	if rawResp.StatusCode != http.StatusForbidden {
		t.Fatalf("HTTP/1.0 missing Host status = %d, want 403", rawResp.StatusCode)
	}
	if got := decodeEnvelope(t, rawResp); got.Error != "bad_host" || got.SchemaVersion != SchemaVersion {
		t.Fatalf("HTTP/1.0 missing Host envelope = %+v", got)
	}
}

func TestBearerAuthCaseInsensitiveSchemeAndWWWAuthenticate(t *testing.T) {
	_, base := newAuthedServer(t, "correct-token", "127.0.0.1")
	client := &http.Client{Timeout: 5 * time.Second}

	for _, scheme := range []string{"Bearer", "bearer", "BEARER", "bEaReR"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/api/v1/state", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", scheme+" correct-token")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("scheme %q status = %d, want 200", scheme, resp.StatusCode)
		}
	}

	const wantChallenge = `Bearer realm="lambe-stateapi"`
	for _, tc := range []struct {
		name, method, path, header string
	}{
		{"missing header GET", http.MethodGet, "/api/v1/state", ""},
		{"missing header POST", http.MethodPost, "/api/v1/refresh", ""},
		{"wrong token", http.MethodGet, "/api/v1/state", "Bearer wrong-token"},
		{"basic scheme", http.MethodGet, "/api/v1/state", "Basic YWRtaW46cGFzcw=="},
		{"empty bearer", http.MethodGet, "/api/v1/state", "bearer   "},
		{"no space", http.MethodPost, "/api/v1/refresh", "Bearercorrect-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), tc.method, base+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", resp.StatusCode)
			}
			if got := resp.Header.Get("WWW-Authenticate"); got != wantChallenge {
				t.Errorf("WWW-Authenticate = %q, want %q", got, wantChallenge)
			}
			got := decodeEnvelope(t, resp)
			if got.SchemaVersion != SchemaVersion || got.Error != "unauthorized" || got.Message == "" {
				t.Errorf("envelope = %+v", got)
			}
		})
	}
}

func TestBearerAuthErrorResponseContractConsistency(t *testing.T) {
	_, base := newAuthedServer(t, "correct-token", "127.0.0.1")
	cases := []struct {
		name, token, host string
		wantStatus        int
		wantCode          string
		wantMessage       string
	}{
		{
			name:        "401 unauthorized",
			token:       "wrong",
			wantStatus:  http.StatusUnauthorized,
			wantCode:    "unauthorized",
			wantMessage: "missing or invalid bearer token",
		},
		{
			name:        "403 bad_host",
			token:       "correct-token",
			host:        "evil.example.com:80",
			wantStatus:  http.StatusForbidden,
			wantCode:    "bad_host",
			wantMessage: "request host does not match the bound loopback address",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := authRequest(t, http.MethodGet, base+"/api/v1/state", tc.token, tc.host)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}
			for key := range resp.Header {
				if strings.HasPrefix(strings.ToLower(key), "access-control-") {
					t.Errorf("unexpected CORS header %q", key)
				}
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.HasSuffix(body, []byte("\n")) {
				t.Errorf("body %q lacks trailing newline", body)
			}
			var enc bytes.Buffer
			j := json.NewEncoder(&enc)
			j.SetEscapeHTML(false)
			if err := j.Encode(ErrorResponse{
				SchemaVersion: SchemaVersion,
				Error:         tc.wantCode,
				Message:       tc.wantMessage,
			}); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(body, enc.Bytes()) {
				t.Errorf("body = %q, want %q", body, enc.Bytes())
			}
		})
	}
}

func TestRequestToken(t *testing.T) {
	for _, tc := range []struct {
		header string
		want   string
	}{
		{"Bearer tok-1", "tok-1"},
		{"bearer  tok-2 ", "tok-2"},
		{"Basic tok-3", ""},
		{"", ""},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/state", nil)
		if tc.header != "" {
			req.Header.Set("Authorization", tc.header)
		}
		if got := RequestToken(req); got != tc.want {
			t.Errorf("RequestToken(%q) = %q, want %q", tc.header, got, tc.want)
		}
	}
}
