package stateapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/httpstate"
)

func TestPeerQuotaURLNormalization(t *testing.T) {
	cases := []struct {
		in    string
		spend bool
		want  string
	}{
		{"http://nucbox:8080", false, "http://nucbox:8080/api/v1/quota"},
		{"http://nucbox:8080/", true, "http://nucbox:8080/api/v1/quota?spend=1"},
		{"https://macmini.ts.net/api/v1/status", false, "https://macmini.ts.net/api/v1/quota"},
		{"https://macmini.ts.net/api/v1/quota", true, "https://macmini.ts.net/api/v1/quota?spend=1"},
	}
	for _, tc := range cases {
		got, err := PeerQuotaURL(tc.in, tc.spend)
		if err != nil {
			t.Fatalf("PeerQuotaURL(%q, %v): %v", tc.in, tc.spend, err)
		}
		if got != tc.want {
			t.Errorf("PeerQuotaURL(%q, %v) = %q, want %q", tc.in, tc.spend, got, tc.want)
		}
	}
}

func TestClientAndQueryPeerQuotas(t *testing.T) {
	const token = "peer-secret-token"
	pct := 42.0
	exp := 60.0
	ahead := false
	willLast := true

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(httpstate.ErrorResponse{SchemaVersion: 1, Error: "unauthorized", Message: "bad token"})
			return
		}
		if r.URL.Path != "/api/v1/quota" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		resp := httpstate.QuotaResponse{
			SchemaVersion: httpstate.SchemaVersion,
			Daemon:        httpstate.DaemonDTO{PID: 99, Machine: "nucbox"},
			Cswap: httpstate.CswapQuotaDTO{
				Available: true,
				Accounts: []httpstate.CswapAccountDTO{{
					Alias: "personal",
					SevenDay: &httpstate.CswapWindowDTO{
						Pct:             &pct,
						ExpectedPct:     &exp,
						AheadOfPace:     &ahead,
						WillLastToReset: &willLast,
						ResetsAt:        "2026-12-30T20:00:00Z",
					},
				}},
			},
		}
		if r.URL.Query().Get("spend") == "1" {
			resp.Spend = &httpstate.SpendSummaryDTO{
				Available:    true,
				TTLSeconds:   600,
				TotalCostUSD: 9.5,
				TotalTokens:  12345,
				Harnesses:    []httpstate.HarnessSpendDTO{{Harness: "claude", TotalCostUSD: 9.5, TotalTokens: 12345}},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)

	// 1. Direct stateapi.Client.Quota
	client, err := NewClient(Endpoint{Addr: srv.Listener.Addr().String(), Token: token}, WithCacheTTL(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	q1, err := client.Quota(context.Background(), false)
	if err != nil {
		t.Fatalf("Client.Quota(false): %v", err)
	}
	if !q1.Cswap.Available || q1.Spend != nil || len(q1.Cswap.Accounts) != 1 {
		t.Fatalf("q1 = %+v", q1)
	}
	q2, err := client.Quota(context.Background(), true)
	if err != nil {
		t.Fatalf("Client.Quota(true): %v", err)
	}
	if q2.Spend == nil || !q2.Spend.Available || q2.Spend.TotalCostUSD != 9.5 {
		t.Fatalf("q2.Spend = %+v", q2.Spend)
	}

	// 2. Multi-host QueryPeerQuotas isolates unauthorized/bad peers without failing healthy ones.
	results := QueryPeerQuotas(context.Background(), []Peer{
		{Name: "nucbox", URL: srv.URL, Token: token},
		{Name: "bad-auth", URL: srv.URL, Token: "wrong"},
	}, true, 2*time.Second)
	if len(results) != 2 {
		t.Fatalf("len = %d, want 2", len(results))
	}
	if results[0].Err != nil || !results[0].Quota.Cswap.Available || results[0].Quota.Spend == nil {
		t.Fatalf("healthy peer = %+v", results[0])
	}
	if results[1].Err == nil || results[1].Kind != "unauthorized" {
		t.Fatalf("bad-auth peer = %+v, want unauthorized error", results[1])
	}
}
