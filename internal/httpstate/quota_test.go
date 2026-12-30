package httpstate

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type fakeQuotaSource struct {
	*fakeSource
	lastReq QuotaRequest
	summary QuotaSummary
	err     error
}

func (f *fakeQuotaSource) Quota(_ context.Context, req QuotaRequest) (QuotaSummary, error) {
	f.lastReq = req
	if f.err != nil {
		return QuotaSummary{}, f.err
	}
	return f.summary, nil
}

func TestQuotaRouteAndMethodGuard(t *testing.T) {
	pct := 57.0
	exp := 71.4
	ahead := false
	willLast := true
	src := &fakeQuotaSource{
		fakeSource: &fakeSource{identity: Daemon{PID: 77, Machine: "nucbox", Version: "v0.21.1"}},
		summary: QuotaSummary{
			AsOf: time.Date(2026, 12, 28, 20, 0, 0, 0, time.UTC),
			Cswap: CswapQuotaDTO{
				Available:           true,
				ActiveAccountNumber: 2,
				Accounts: []CswapAccountDTO{{
					Number: 1,
					Alias:  "personal",
					Plan:   "Ultra",
					SevenDay: &CswapWindowDTO{
						Pct:                   &pct,
						ResetsAt:              "2026-12-30T20:00:00Z",
						ExpectedPct:           &exp,
						AheadOfPace:           &ahead,
						WillLastToReset:       &willLast,
						ProjectedExhaustionAt: "2027-01-01T14:21:08Z",
					},
				}},
			},
			Spend: &SpendSummaryDTO{
				Available:    true,
				TTLSeconds:   600,
				Since:        "2026-12-22",
				TotalCostUSD: 12.34,
				TotalTokens:  500000,
				Harnesses:    []HarnessSpendDTO{{Harness: "claude", TotalCostUSD: 12.34, TotalTokens: 500000}},
			},
		},
	}

	srv := New(src, mustListen(t))
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	go func() { _ = srv.Start() }()
	base := "http://" + srv.Addr().String()

	var got QuotaResponse
	if err := getJSON(t, base+"/api/v1/quota", &got); err != nil {
		t.Fatalf("GET /api/v1/quota: %v", err)
	}
	if src.lastReq.IncludeSpend {
		t.Fatal("default GET /api/v1/quota unexpectedly set IncludeSpend=true")
	}
	if got.SchemaVersion != SchemaVersion || got.Daemon.Machine != "nucbox" {
		t.Fatalf("header = %+v", got)
	}
	if !got.Cswap.Available || len(got.Cswap.Accounts) != 1 {
		t.Fatalf("cswap = %+v", got.Cswap)
	}
	w := got.Cswap.Accounts[0].SevenDay
	if w == nil || w.Pct == nil || *w.Pct != 57.0 || w.ExpectedPct == nil || *w.ExpectedPct != 71.4 ||
		w.AheadOfPace == nil || *w.AheadOfPace || w.WillLastToReset == nil || !*w.WillLastToReset ||
		w.ResetsAt != "2026-12-30T20:00:00Z" || w.ProjectedExhaustionAt != "2027-01-01T14:21:08Z" {
		t.Fatalf("seven_day = %+v", w)
	}

	if err := getJSON(t, base+"/api/v1/quota?spend=1", &got); err != nil {
		t.Fatalf("GET /api/v1/quota?spend=1: %v", err)
	}
	if !src.lastReq.IncludeSpend {
		t.Fatal("GET /api/v1/quota?spend=1 did not set IncludeSpend=true")
	}
	if got.Spend == nil || !got.Spend.Available || got.Spend.TotalCostUSD != 12.34 {
		t.Fatalf("spend = %+v", got.Spend)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, base+"/api/v1/quota", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/v1/quota = %d, want 405", resp.StatusCode)
	}
}

func TestQuotaRouteUnavailableAndEmptySlices(t *testing.T) {
	// Source without quotaSource answers 503 with structured JSON error envelope.
	srv := New(&fakeSource{identity: Daemon{PID: 1}}, mustListen(t))
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	go func() { _ = srv.Start() }()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+srv.Addr().String()+"/api/v1/quota", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unwired status = %d, want 503 (%s)", resp.StatusCode, body)
	}

	// NewQuotaResponse encodes nil slices as [] never null.
	raw, err := json.Marshal(NewQuotaResponse(QuotaSummary{Spend: &SpendSummaryDTO{}}, Daemon{PID: 1}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"accounts":[]`) || !strings.Contains(string(raw), `"harnesses":[]`) {
		t.Fatalf("nil slices did not encode as []: %s", raw)
	}
}


func TestQuotaSourceErrorHeadAndQueryVariants(t *testing.T) {
	src := &fakeQuotaSource{
		fakeSource: &fakeSource{identity: Daemon{PID: 1}},
		summary:    QuotaSummary{Cswap: CswapQuotaDTO{Accounts: []CswapAccountDTO{}}},
	}
	srv := New(src, mustListen(t))
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	go func() { _ = srv.Start() }()
	base := "http://" + srv.Addr().String()
	client := &http.Client{Timeout: 5 * time.Second}

	for _, tc := range []struct {
		query string
		want  bool
	}{
		{"", false},
		{"?spend=0", false},
		{"?spend=true", true},
		{"?spend=yes", true},
	} {
		var got QuotaResponse
		if err := getJSON(t, base+"/api/v1/quota"+tc.query, &got); err != nil {
			t.Fatalf("GET /api/v1/quota%s: %v", tc.query, err)
		}
		if src.lastReq.IncludeSpend != tc.want {
			t.Errorf("query %q IncludeSpend = %v, want %v", tc.query, src.lastReq.IncludeSpend, tc.want)
		}
	}

	headReq, err := http.NewRequestWithContext(t.Context(), http.MethodHead, base+"/api/v1/quota", nil)
	if err != nil {
		t.Fatal(err)
	}
	headResp, err := client.Do(headReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = headResp.Body.Close()
	if headResp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD /api/v1/quota = %d, want 200", headResp.StatusCode)
	}

	src.err = context.DeadlineExceeded
	getReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/api/v1/quota", nil)
	if err != nil {
		t.Fatal(err)
	}
	errResp, err := client.Do(getReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = errResp.Body.Close() }()
	if errResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("quota error status = %d, want 503", errResp.StatusCode)
	}
	if got := decodeEnvelope(t, errResp); got.Error != "quota_unavailable" {
		t.Fatalf("quota error envelope = %+v", got)
	}
}
