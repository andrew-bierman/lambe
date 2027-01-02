package httpstate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type actingSource struct {
	*fakeSource
	err error
}

func (a actingSource) Act(_ context.Context, req ActionRequest, _ string) (ActionResponse, error) {
	return ActionResponse{Schema: ActionSchema, Action: req.Action, Issue: req.Issue}, a.err
}

func TestActionRoute(t *testing.T) {
	t.Parallel()
	const ok = `{"schema":"abacus.action.v1","action":"stop","issue":"p-1","dry_run":false}`
	for name, tc := range map[string]struct {
		method, body string
		keys         []string
		err          error
		status       int
		code         string
	}{
		"applied":            {body: ok, keys: []string{"k"}, status: http.StatusOK},
		"preview":            {body: `{"schema":"abacus.action.v1","action":"retry","issue":"p-1"}`, status: http.StatusOK},
		"missing key":        {body: ok, status: http.StatusBadRequest, code: CodeBadRequest},
		"two keys":           {body: ok, keys: []string{"a", "b"}, status: http.StatusBadRequest, code: CodeBadRequest},
		"wrong schema":       {body: `{"schema":"v0","action":"stop","issue":"p-1"}`, status: http.StatusBadRequest, code: CodeBadRequest},
		"flag as issue":      {body: `{"schema":"abacus.action.v1","action":"stop","issue":"-x"}`, status: http.StatusBadRequest, code: CodeBadRequest},
		"add needs workflow": {body: `{"schema":"abacus.action.v1","action":"add","issue":"p-1"}`, status: http.StatusBadRequest, code: CodeBadRequest},
		"store":              {body: `{"schema":"abacus.action.v1","action":"stop","issue":"p-1","store":"api"}`, status: http.StatusOK},
		"bad store":          {body: `{"schema":"abacus.action.v1","action":"stop","issue":"p-1","store":"a\nb"}`, status: http.StatusBadRequest, code: CodeBadRequest},
		"unknown field":      {body: `{"schema":"abacus.action.v1","action":"stop","issue":"p-1","x":1}`, status: http.StatusBadRequest, code: CodeBadRequest},
		"not found":          {body: ok, keys: []string{"k"}, err: NewActionError(CodeNotFound, "no"), status: http.StatusNotFound, code: CodeNotFound},
		"conflict":           {body: ok, keys: []string{"k"}, err: NewActionError(CodeStateChanged, "no"), status: http.StatusConflict, code: CodeStateChanged},
		"refused":            {body: ok, keys: []string{"k"}, err: NewActionError(CodeNotOwner, "no"), status: http.StatusUnprocessableEntity, code: CodeNotOwner},
		"unknown outcome":    {body: ok, keys: []string{"k"}, err: NewActionError(CodeUnknownOutcome, "no"), status: http.StatusServiceUnavailable, code: CodeUnknownOutcome},
		"wrong method":       {method: http.MethodGet, status: http.StatusMethodNotAllowed, code: "method_not_allowed"},
		"wrong verb":         {method: http.MethodDelete, status: http.StatusMethodNotAllowed, code: "method_not_allowed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := New(actingSource{fakeSource: &fakeSource{}, err: tc.err}, nil)
			method := tc.method
			if method == "" {
				method = http.MethodPost
			}
			req := httptest.NewRequest(method, "/api/v1/actions", strings.NewReader(tc.body))
			for _, key := range tc.keys {
				req.Header.Add("Idempotency-Key", key)
			}
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			var got struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if rec.Code != tc.status || got.Error != tc.code {
				t.Fatalf("status %d %s, want %d %q", rec.Code, rec.Body, tc.status, tc.code)
			}
		})
	}
}
