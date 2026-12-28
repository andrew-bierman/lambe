package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/httpstate"
)

const sampleCswapJSON = `{
  "schemaVersion": 1,
  "activeAccountNumber": 2,
  "accounts": [
    {
      "number": 1,
      "email": "personal@example.com",
      "alias": "personal",
      "active": false,
      "usageStatus": "ok",
      "usageFetchedAt": "2026-12-28T20:00:00+00:00",
      "plan": {"label": "Ultra", "tier": "default_claude_max_20x"},
      "usage": {
        "fiveHour": {
          "pct": 12.5,
          "resetsAt": "2026-12-28T23:00:00+00:00",
          "expectedPct": 25.0,
          "aheadOfPace": false,
          "willLastToReset": true
        },
        "sevenDay": {
          "pct": 57.0,
          "resetsAt": "2026-12-30T20:00:00+00:00",
          "expectedPct": 71.4,
          "aheadOfPace": false,
          "projectedExhaustionAt": "2027-01-01T14:21:08Z",
          "willLastToReset": true
        },
        "scoped": [
          {
            "name": "Fable",
            "pct": 33.0,
            "resetsAt": "2026-12-30T20:00:00+00:00",
            "expectedPct": 71.4,
            "aheadOfPace": false,
            "projectedExhaustionAt": "2027-01-07T23:20:09Z",
            "willLastToReset": true
          }
        ]
      }
    },
    {
      "number": 2,
      "email": "work@example.com",
      "alias": "work",
      "active": true,
      "disabled": true,
      "usage": {"sevenDay": {"pct": 99.0}}
    }
  ]
}`

func TestParseCswapListPreservesPaceAndSkipsDisabled(t *testing.T) {
	now := time.Date(2026, 12, 28, 20, 10, 0, 0, time.UTC)
	got, err := ParseCswapList([]byte(sampleCswapJSON), now)
	if err != nil {
		t.Fatalf("ParseCswapList: %v", err)
	}
	if !got.Available || got.ActiveAccountNumber != 2 || len(got.Accounts) != 1 {
		t.Fatalf("got = %+v, want 1 enabled account", got)
	}
	acc := got.Accounts[0]
	if acc.Alias != "personal" || acc.Plan != "Ultra" || acc.PlanTier != "default_claude_max_20x" {
		t.Fatalf("account = %+v", acc)
	}
	if acc.FiveHour == nil || acc.FiveHour.Pct == nil || *acc.FiveHour.Pct != 12.5 {
		t.Fatalf("five_hour = %+v", acc.FiveHour)
	}
	sd := acc.SevenDay
	if sd == nil || sd.Pct == nil || *sd.Pct != 57.0 ||
		sd.ExpectedPct == nil || *sd.ExpectedPct != 71.4 ||
		sd.AheadOfPace == nil || *sd.AheadOfPace ||
		sd.WillLastToReset == nil || !*sd.WillLastToReset ||
		sd.ResetsAt != "2026-12-30T20:00:00Z" ||
		sd.ProjectedExhaustionAt != "2027-01-01T14:21:08Z" {
		t.Fatalf("seven_day = %+v", sd)
	}
	if len(acc.Scoped) != 1 || acc.Scoped[0].Name != "Fable" || *acc.Scoped[0].Pct != 33.0 {
		t.Fatalf("scoped = %+v", acc.Scoped)
	}
}

func TestHostQuotaCollectorCachesCoalescesAndClampsSpendTTL(t *testing.T) {
	now := time.Date(2026, 12, 28, 20, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	var cswapCalls, spendCalls atomic.Int32
	cswapStarted := make(chan struct{}, 1)
	cswapRelease := make(chan struct{})
	var seenOffline atomic.Bool

	collector := NewHostQuotaCollector(HostQuotaOptions{
		CswapBin:       "/fake/cswap",
		CCUsageBin:     "/fake/ccusage",
		CswapTTL:       30 * time.Second,
		SpendTTL:       10 * time.Second, // must clamp up to MinSpendTTL (5m)
		SpendHarnesses: []string{"claude", "codex"},
		LookPath:       func(bin string) (string, error) { return bin, nil },
		Now:            nowFn,
		Runner: func(ctx context.Context, bin string, args []string, _ int64) ([]byte, error) {
			switch bin {
			case "/fake/cswap":
				cswapCalls.Add(1)
				select {
				case cswapStarted <- struct{}{}:
				default:
				}
				select {
				case <-cswapRelease:
					return []byte(sampleCswapJSON), nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			case "/fake/ccusage":
				spendCalls.Add(1)
				if slices.Contains(args, "--offline") && slices.Contains(args, "--json") {
					seenOffline.Store(true)
				}
				if len(args) > 0 && args[0] == "claude" {
					return []byte(`{"daily":[{"date":"2026-12-28","costUSD":3.25,"totalTokens":10000,"inputTokens":2000,"outputTokens":1000,"cacheReadTokens":7000}]}`), nil
				}
				return []byte(`{"daily":[],"totals":{"costUSD":0,"totalTokens":0}}`), nil
			default:
				return nil, errors.New("unexpected bin")
			}
		},
	})

	// 6 concurrent cold cswap reads must coalesce into exactly 1 subprocess.
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q, err := collector.Read(context.Background(), httpstate.QuotaRequest{IncludeSpend: false})
			if err != nil || !q.Cswap.Available || q.Spend != nil {
				t.Errorf("concurrent read = %+v, %v", q, err)
			}
		}()
	}
	<-cswapStarted
	time.Sleep(15 * time.Millisecond)
	close(cswapRelease)
	wg.Wait()
	if got := cswapCalls.Load(); got != 1 {
		t.Fatalf("cswap calls = %d, want 1", got)
	}

	// Within 30s TTL: cached hit, no new cswap spawn.
	advance(15 * time.Second)
	q, err := collector.Read(context.Background(), httpstate.QuotaRequest{IncludeSpend: true})
	if err != nil {
		t.Fatal(err)
	}
	if !q.Cswap.Cached || cswapCalls.Load() != 1 {
		t.Fatalf("expected cached cswap hit: cached=%v calls=%d", q.Cswap.Cached, cswapCalls.Load())
	}
	if q.Spend == nil || !q.Spend.Available || q.Spend.TTLSeconds != int(MinSpendTTL.Seconds()) {
		t.Fatalf("spend = %+v, want available with clamped 300s TTL", q.Spend)
	}
	if !seenOffline.Load() {
		t.Fatal("ccusage was not invoked with --offline --json")
	}
	if q.Spend.TotalCostUSD != 3.25 || q.Spend.TotalTokens != 10000 || len(q.Spend.Harnesses) != 1 {
		t.Fatalf("spend totals = %+v", q.Spend)
	}
	initialSpendCalls := spendCalls.Load()

	// After 2m (< MinSpendTTL 5m): cswap refreshes, spend stays cached!
	advance(2 * time.Minute)
	q2, err := collector.Read(context.Background(), httpstate.QuotaRequest{IncludeSpend: true})
	if err != nil {
		t.Fatal(err)
	}
	if cswapCalls.Load() != 2 {
		t.Fatalf("cswap should have refreshed after 2m: calls=%d", cswapCalls.Load())
	}
	if !q2.Spend.Cached || spendCalls.Load() != initialSpendCalls {
		t.Fatalf("spend must remain cached under MinSpendTTL: cached=%v calls=%d", q2.Spend.Cached, spendCalls.Load())
	}

	// After another 4m (total 6m >= 5m): spend refreshes.
	advance(4 * time.Minute)
	q3, err := collector.Read(context.Background(), httpstate.QuotaRequest{IncludeSpend: true})
	if err != nil {
		t.Fatal(err)
	}
	if q3.Spend.Cached || spendCalls.Load() <= initialSpendCalls {
		t.Fatalf("spend should have refreshed after 6m: cached=%v calls=%d", q3.Spend.Cached, spendCalls.Load())
	}
}

func TestHostQuotaCollectorDegradesGracefullyWhenBinariesMissing(t *testing.T) {
	collector := NewHostQuotaCollector(HostQuotaOptions{
		LookPath: func(string) (string, error) { return "", os.ErrNotExist },
	})
	q, err := collector.Read(context.Background(), httpstate.QuotaRequest{IncludeSpend: true})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if q.Cswap.Available || q.Cswap.Note == "" || q.Cswap.Accounts == nil {
		t.Fatalf("cswap missing degradation = %+v", q.Cswap)
	}
	if q.Spend == nil || q.Spend.Available || q.Spend.Note == "" || q.Spend.Harnesses == nil {
		t.Fatalf("spend missing degradation = %+v", q.Spend)
	}
}

func TestDaemonStateSourceServesQuotaBehindBearerAuth(t *testing.T) {
	collector := NewHostQuotaCollector(HostQuotaOptions{
		CswapBin: "/fake/cswap",
		LookPath: func(bin string) (string, error) { return bin, nil },
		Runner: func(context.Context, string, []string, int64) ([]byte, error) {
			return []byte(sampleCswapJSON), nil
		},
	})
	src := NewStateSource(NewRunRegistry(nil, nil), &ReportCache{}, nil)
	src.Identify("nucbox", "v0.21.1", "")
	src.quotaFn = collector.Read

	ln, err := httpstate.ListenLoopback()
	if err != nil {
		t.Fatal(err)
	}
	srv := httpstate.New(src, ln)
	const token = "secret-bearer-token"
	srv.Wrap(httpstate.BearerAuth(token, loopbackHost(ln.Addr())))
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	go func() { _ = srv.Start() }()

	base := "http://" + srv.Addr().String()
	// Unauthenticated request rejected.
	unauthReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/api/v1/quota", nil)
	if err != nil {
		t.Fatal(err)
	}
	unauth, err := http.DefaultClient.Do(unauthReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", unauth.StatusCode)
	}

	// Authenticated request succeeds with cswap pace fields.
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/api/v1/quota", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("auth status = %d, want 200", resp.StatusCode)
	}
	var got httpstate.QuotaResponse
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if !got.Cswap.Available || len(got.Cswap.Accounts) != 1 || got.Cswap.Accounts[0].Alias != "personal" {
		t.Fatalf("got = %+v", got)
	}
}
