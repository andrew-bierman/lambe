package httpstate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type fullFakeSource struct {
	*fakeSource
	config        ConfigSummaryDTO
	configErr     error
	claims        []OrphanClaim
	claimsAsOf    time.Time
	claimsErr     error
	releaseResp   ClaimReleaseResponse
	releaseErr    error
	lastRelease   ClaimReleaseRequest
	spawnResp     RunSpawnResponse
	spawnErr      error
	lastSpawn     RunSpawnRequest
	cancelResp    RunCancelResponse
	cancelErr     error
	lastCancel    RunCancelRequest
	enqueueResp   EnqueueResponse
	enqueueErr    error
	lastEnqueue   EnqueueRequest
	lastIdempKey  string
	enqueueCalled int
}

func (f *fullFakeSource) Config(context.Context) (ConfigSummaryDTO, error) {
	return f.config, f.configErr
}

func (f *fullFakeSource) Claims(context.Context) ([]OrphanClaim, time.Time, error) {
	return f.claims, f.claimsAsOf, f.claimsErr
}

func (f *fullFakeSource) ReleaseClaim(_ context.Context, req ClaimReleaseRequest) (ClaimReleaseResponse, error) {
	f.lastRelease = req
	return f.releaseResp, f.releaseErr
}

func (f *fullFakeSource) SpawnRun(_ context.Context, req RunSpawnRequest) (RunSpawnResponse, error) {
	f.lastSpawn = req
	return f.spawnResp, f.spawnErr
}

func (f *fullFakeSource) CancelRun(_ context.Context, req RunCancelRequest) (RunCancelResponse, error) {
	f.lastCancel = req
	return f.cancelResp, f.cancelErr
}

func (f *fullFakeSource) Enqueue(_ context.Context, req EnqueueRequest, key string) (EnqueueResponse, error) {
	f.enqueueCalled++
	f.lastEnqueue = req
	f.lastIdempKey = key
	return f.enqueueResp, f.enqueueErr
}

func TestParityRoutesAndErrors(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	src := &fullFakeSource{
		fakeSource: &fakeSource{
			identity: Daemon{PID: 77, Machine: "box", Actor: "lambe@box", Version: "v1.0.0"},
			issueID:  "config",
			issue:    IssueState{State: "running", Attempt: 1},
			issueOK:  true,
		},
		config: ConfigSummaryDTO{
			Machine:        "box",
			Actor:          "lambe@box",
			Harness:        "claude",
			StateAPIEnable: true,
			StateAPIAddr:   "127.0.0.1:0",
			Trackers:       []ConfigTrackerDTO{{Name: "local", Type: "repo", Path: "/repo"}},
			Workflows:      []ConfigWorkflowDTO{{Name: "Review", Label: "lambe:review", Path: "/repo/REVIEW.md"}},
		},
		claims: []OrphanClaim{
			{Issue: "T-9", Owner: "lambe@box", Workspace: "/ws/T-9", WorkspacePresent: true, Since: now.Add(-10 * time.Minute), Reason: "legacy-blocked"},
		},
		claimsAsOf:  now,
		releaseResp: ClaimReleaseResponse{Issue: "T-9", Released: true, Forced: true},
		spawnResp:   RunSpawnResponse{Handle: "T-11", IssueID: "T-11", Status: "pending"},
		cancelResp:  RunCancelResponse{Handle: "T-11", State: "canceled", Outcome: "canceled by caller"},
	}

	srv := New(src, mustListen(t))
	srv.Wrap(BearerAuth("tok", "127.0.0.1"))
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	go func() { _ = srv.Start() }()
	base := "http://" + srv.Addr().String()

	do := func(method, path, body string) *http.Response {
		t.Helper()
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, base+path, r)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer tok")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	t.Run("GET config shadows issue named config", func(t *testing.T) {
		resp := do(http.MethodGet, "/api/v1/config", "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		var got ConfigResponse
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if got.SchemaVersion != SchemaVersion || got.Daemon.PID != 77 || got.Config.Harness != "claude" || len(got.Config.Trackers) != 1 || len(got.Config.Workflows) != 1 {
			t.Fatalf("config = %+v", got)
		}
	})

	t.Run("GET claims returns orphan claims", func(t *testing.T) {
		resp := do(http.MethodGet, "/api/v1/claims", "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		var got ClaimsResponse
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if got.SchemaVersion != SchemaVersion || len(got.Claims) != 1 || got.Claims[0].Issue != "T-9" || !got.Claims[0].WorkspacePresent {
			t.Fatalf("claims = %+v", got)
		}
	})

	t.Run("POST claims release validates and succeeds", func(t *testing.T) {
		resp := do(http.MethodPost, "/api/v1/claims/release", `{"issue":"T-9","force":true}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		var got ClaimReleaseResponse
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if !got.Released || !got.Forced || got.Issue != "T-9" || src.lastRelease.Issue != "T-9" {
			t.Fatalf("release = %+v (last %+v)", got, src.lastRelease)
		}
		if bad := do(http.MethodPost, "/api/v1/claims/release", `{"issue":"-bad"}`); bad.StatusCode != http.StatusBadRequest {
			t.Fatalf("bad issue status = %d, want 400", bad.StatusCode)
		}
		src.releaseErr = ErrClaimReleaseInvalid
		t.Cleanup(func() { src.releaseErr = nil })
		if refused := do(http.MethodPost, "/api/v1/claims/release", `{"issue":"T-9"}`); refused.StatusCode != http.StatusUnprocessableEntity {
			t.Fatalf("refused status = %d, want 422", refused.StatusCode)
		}
		src.releaseErr = nil
	})

	t.Run("POST runs spawn validates, maps depth refusal, and accepts", func(t *testing.T) {
		resp := do(http.MethodPost, "/api/v1/runs/spawn", `{"issue_id":"T-11","prompt":"fix it","workspace":"/ws","caller_depth":0}`)
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("status = %d, want 202", resp.StatusCode)
		}
		var got RunSpawnResponse
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if got.Handle != "T-11" || got.Status != "pending" || src.lastSpawn.Prompt != "fix it" {
			t.Fatalf("spawn = %+v (last %+v)", got, src.lastSpawn)
		}
		if bad := do(http.MethodPost, "/api/v1/runs/spawn", `{"issue_id":"T-11","caller_depth":-1}`); bad.StatusCode != http.StatusBadRequest {
			t.Fatalf("negative depth status = %d, want 400", bad.StatusCode)
		}
		src.spawnErr = ErrRunDepthRefused
		if refused := do(http.MethodPost, "/api/v1/runs/spawn", `{"issue_id":"T-11","caller_depth":1}`); refused.StatusCode != http.StatusForbidden {
			t.Fatalf("depth refused status = %d, want 403", refused.StatusCode)
		}
		src.spawnErr = ErrRunInvalid
		if inv := do(http.MethodPost, "/api/v1/runs/spawn", `{"issue_id":"T-11"}`); inv.StatusCode != http.StatusUnprocessableEntity {
			t.Fatalf("invalid run status = %d, want 422", inv.StatusCode)
		}
		src.spawnErr = nil
	})

	t.Run("POST runs cancel maps 200, 400, 404, 422", func(t *testing.T) {
		resp := do(http.MethodPost, "/api/v1/runs/cancel", `{"handle":"T-11"}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		var got RunCancelResponse
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if got.Handle != "T-11" || got.State != "canceled" {
			t.Fatalf("cancel = %+v", got)
		}
		if bad := do(http.MethodPost, "/api/v1/runs/cancel", `{"handle":"has space"}`); bad.StatusCode != http.StatusBadRequest {
			t.Fatalf("bad handle status = %d, want 400", bad.StatusCode)
		}
		src.cancelErr = ErrRunNotFound
		if nf := do(http.MethodPost, "/api/v1/runs/cancel", `{"handle":"T-404"}`); nf.StatusCode != http.StatusNotFound {
			t.Fatalf("not found status = %d, want 404", nf.StatusCode)
		}
		src.cancelErr = ErrRunInvalid
		if inv := do(http.MethodPost, "/api/v1/runs/cancel", `{"handle":"T-11"}`); inv.StatusCode != http.StatusUnprocessableEntity {
			t.Fatalf("refused cancel status = %d, want 422", inv.StatusCode)
		}
		src.cancelErr = nil
	})

	t.Run("wrong methods return 405 with Allow header", func(t *testing.T) {
		cases := []struct {
			method, path, wantAllow string
		}{
			{http.MethodPost, "/api/v1/config", "GET, HEAD"},
			{http.MethodPost, "/api/v1/claims", "GET, HEAD"},
			{http.MethodGet, "/api/v1/claims/release", "POST"},
			{http.MethodGet, "/api/v1/runs/spawn", "POST"},
			{http.MethodGet, "/api/v1/runs/cancel", "POST"},
		}
		for _, tc := range cases {
			resp := do(tc.method, tc.path, "")
			if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != tc.wantAllow {
				t.Errorf("%s %s = %d Allow=%q, want 405 Allow=%q", tc.method, tc.path, resp.StatusCode, resp.Header.Get("Allow"), tc.wantAllow)
			}
		}
	})
}

func TestParityOptionalInterfacesReturn503WhenUnwired(t *testing.T) {
	ts := httptest.NewServer(handlerFor(&fakeSource{}))
	defer ts.Close()
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodGet, "/api/v1/config", ""},
		{http.MethodGet, "/api/v1/claims", ""},
		{http.MethodPost, "/api/v1/claims/release", `{"issue":"T-1"}`},
		{http.MethodPost, "/api/v1/runs/spawn", `{"issue_id":"T-1"}`},
		{http.MethodPost, "/api/v1/runs/cancel", `{"handle":"T-1"}`},
	} {
		req, err := http.NewRequest(tc.method, ts.URL+tc.path, strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("%s %s = %d, want 503", tc.method, tc.path, resp.StatusCode)
		}
	}
}

func TestMCPMountInheritsBearerAuthAndLoopbackGuard(t *testing.T) {
	srv := New(&fakeSource{}, mustListen(t))
	srv.Wrap(BearerAuth("secret", "127.0.0.1"))
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	go func() { _ = srv.Start() }()
	base := "http://" + srv.Addr().String()

	// Unmounted /mcp answers 404 with valid token.
	resp := contractRequest(t, http.MethodPost, base+"/mcp", "secret", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unmounted /mcp status = %d, want 404", resp.StatusCode)
	}

	// Mounted /mcp sits behind BearerAuth + Host guard.
	mounted := New(&fakeSource{}, mustListen(t))
	mounted.SetMCPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "method": r.Method})
	}))
	mounted.Wrap(BearerAuth("secret", "127.0.0.1"))
	t.Cleanup(func() { _ = mounted.Shutdown(context.Background()) })
	go func() { _ = mounted.Start() }()
	mbase := "http://" + mounted.Addr().String()

	if r := contractRequest(t, http.MethodPost, mbase+"/mcp", "", ""); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token /mcp = %d, want 401", r.StatusCode)
	}
	if r := contractRequest(t, http.MethodPost, mbase+"/mcp", "secret", "evil.example:80"); r.StatusCode != http.StatusForbidden {
		t.Fatalf("bad host /mcp = %d, want 403", r.StatusCode)
	}
	okResp := contractRequest(t, http.MethodPost, mbase+"/mcp", "secret", "")
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("authed /mcp = %d, want 200", okResp.StatusCode)
	}
	for k := range okResp.Header {
		if strings.HasPrefix(strings.ToLower(k), "access-control-") {
			t.Errorf("unexpected CORS header %q on /mcp", k)
		}
	}
	body, err := io.ReadAll(okResp.Body)
	if err != nil || !bytes.Contains(body, []byte(`"ok":true`)) {
		t.Fatalf("body = %q, err = %v", body, err)
	}
}

func TestNewConfigAndClaimsEmptyListsEncodeAsArrays(t *testing.T) {
	cfgRaw, err := json.Marshal(NewConfigResponse(ConfigSummaryDTO{}, Daemon{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"trackers":[]`, `"workflows":[]`} {
		if !strings.Contains(string(cfgRaw), want) {
			t.Errorf("config response missing %s: %s", want, cfgRaw)
		}
	}
	claimsRaw, err := json.Marshal(NewClaimsResponse(nil, time.Time{}, Daemon{}, time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(claimsRaw), `"claims":[]`) {
		t.Errorf("claims response missing empty array: %s", claimsRaw)
	}
	if !errors.Is(ErrRunDepthRefused, ErrRunDepthRefused) {
		t.Fatal("sentinel check")
	}
}


func TestParitySourceErrorsMapTo503(t *testing.T) {
	src := &fullFakeSource{
		fakeSource: &fakeSource{},
		configErr:  errors.New("config read failed"),
		claimsErr:  errors.New("claims read failed"),
		releaseErr: errors.New("tracker offline"),
		spawnErr:   errors.New("tracker offline"),
		cancelErr:  errors.New("kill error"),
	}
	ts := httptest.NewServer(handlerFor(src))
	defer ts.Close()
	client := &http.Client{Timeout: 5 * time.Second}

	for _, tc := range []struct {
		method, path, body, wantCode string
	}{
		{http.MethodGet, "/api/v1/config", "", "config_unavailable"},
		{http.MethodGet, "/api/v1/claims", "", "claims_unavailable"},
		{http.MethodPost, "/api/v1/claims/release", `{"issue":"T-1"}`, "claims_unavailable"},
		{http.MethodPost, "/api/v1/runs/spawn", `{"issue_id":"T-1"}`, "control_unavailable"},
		{http.MethodPost, "/api/v1/runs/cancel", `{"handle":"T-1"}`, "control_unavailable"},
	} {
		req, err := http.NewRequestWithContext(t.Context(), tc.method, ts.URL+tc.path, strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got := decodeEnvelope(t, resp)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable || got.Error != tc.wantCode {
			t.Errorf("%s %s = %d (%+v), want 503 %s", tc.method, tc.path, resp.StatusCode, got, tc.wantCode)
		}
	}
}
