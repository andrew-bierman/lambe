package httpstate

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestEnqueueRouteValidationAndOutcomes(t *testing.T) {
	src := &fullFakeSource{
		fakeSource: &fakeSource{identity: Daemon{PID: 11, Machine: "box"}},
		enqueueResp: EnqueueResponse{
			Issue:         "T-1",
			Workflow:      "Repo tasks",
			ReceiptID:     "rcpt-1",
			Applied:       true,
			WouldAddLabel: true,
		},
	}
	srv := New(src, mustListen(t))
	srv.Wrap(BearerAuth("tok", "127.0.0.1"))
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	go func() { _ = srv.Start() }()
	base := "http://" + srv.Addr().String()
	client := &http.Client{Timeout: 5 * time.Second}

	do := func(method, body string, keys ...string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, base+"/api/v1/enqueue", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set("Content-Type", "application/json")
		for _, k := range keys {
			req.Header.Add("Idempotency-Key", k)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	t.Run("preview succeeds without idempotency key", func(t *testing.T) {
		src.enqueueResp = EnqueueResponse{Issue: "T-1", Workflow: "Repo tasks", Applied: false, WouldAddLabel: true}
		for _, body := range []string{
			`{"issue":"T-1","workflow":"Repo tasks"}`,
			`{"issue":"T-1","workflow":"Repo tasks","dry_run":true}`,
		} {
			resp := do(http.MethodPost, body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("preview %s status = %d, want 200", body, resp.StatusCode)
			}
			var got EnqueueResponse
			if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
				t.Fatal(err)
			}
			if got.SchemaVersion != SchemaVersion || got.Applied || !got.WouldAddLabel {
				t.Fatalf("preview = %+v", got)
			}
		}
	})

	t.Run("apply requires single valid idempotency key and forwards it", func(t *testing.T) {
		src.enqueueResp = EnqueueResponse{Issue: "T-1", Workflow: "Repo tasks", ReceiptID: "rcpt-42", Applied: true, WouldAddLabel: true}
		for _, bad := range [][]string{
			nil,
			{""},
			{"has space"},
			{"k1", "k2"},
		} {
			resp := do(http.MethodPost, `{"issue":"T-1","workflow":"Repo tasks","dry_run":false}`, bad...)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("keys=%v status = %d, want 400", bad, resp.StatusCode)
			}
			if got := decodeEnvelope(t, resp); got.Error != "bad_request" {
				t.Fatalf("keys=%v envelope = %+v", bad, got)
			}
		}

		resp := do(http.MethodPost, `{"issue":"T-1","workflow":"Repo tasks","dry_run":false}`, "idemp-42")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("apply status = %d, want 200", resp.StatusCode)
		}
		var got EnqueueResponse
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if got.SchemaVersion != SchemaVersion || !got.Applied || got.ReceiptID != "rcpt-42" || src.lastIdempKey != "idemp-42" {
			t.Fatalf("apply = %+v (lastKey=%q)", got, src.lastIdempKey)
		}
	})

	t.Run("malformed payloads return 400", func(t *testing.T) {
		for _, body := range []string{
			`{`,
			`{"issue":"T-1","workflow":"Repo","extra":1}`,
			`{"issue":"T-1","workflow":"Repo"}{"trailing":1}`,
			`{"issue":"-T-1","workflow":"Repo"}`,
			`{"issue":"T 1","workflow":"Repo"}`,
			`{"issue":"T-1","workflow":"  Repo"}`,
			`{"issue":"","workflow":"Repo"}`,
		} {
			resp := do(http.MethodPost, body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("body %s status = %d, want 400", body, resp.StatusCode)
			}
		}
	})

	t.Run("error mappings for 422, 409, and 503", func(t *testing.T) {
		for _, tc := range []struct {
			err        error
			wantStatus int
			wantCode   string
		}{
			{ErrEnqueueInvalid, http.StatusUnprocessableEntity, "enqueue_invalid"},
			{ErrEnqueueConflict, http.StatusConflict, "enqueue_conflict"},
			{errors.New("tracker down"), http.StatusServiceUnavailable, "enqueue_unavailable"},
		} {
			src.enqueueErr = tc.err
			resp := do(http.MethodPost, `{"issue":"T-1","workflow":"Repo tasks"}`)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("err=%v status = %d, want %d", tc.err, resp.StatusCode, tc.wantStatus)
			}
			if got := decodeEnvelope(t, resp); got.Error != tc.wantCode || got.SchemaVersion != SchemaVersion {
				t.Fatalf("err=%v envelope = %+v", tc.err, got)
			}
		}
		src.enqueueErr = nil
	})

	t.Run("wrong method returns 405 Allow POST", func(t *testing.T) {
		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			resp := do(method, "")
			if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != http.MethodPost {
				t.Errorf("%s /api/v1/enqueue = %d Allow=%q, want 405 POST", method, resp.StatusCode, resp.Header.Get("Allow"))
			}
		}
	})
}

func TestEnqueueRouteUnavailableWhenUnwired(t *testing.T) {
	ts := httptest.NewServer(handlerFor(&fakeSource{}))
	defer ts.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/v1/enqueue", strings.NewReader(`{"issue":"T-1","workflow":"Repo"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unwired status = %d, want 503", resp.StatusCode)
	}
	if got := decodeEnvelope(t, resp); got.Error != "enqueue_unavailable" {
		t.Fatalf("unwired envelope = %+v", got)
	}
}
