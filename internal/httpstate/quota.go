package httpstate

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
)

// ErrQuotaUnavailable reports that host quota/spend reads are not wired on the source.
var ErrQuotaUnavailable = errors.New("host quota telemetry is unavailable")

// QuotaRequest configures one read of GET /api/v1/quota.
type QuotaRequest struct {
	// IncludeSpend asks for the optional long-TTL offline ccusage spend summary.
	IncludeSpend bool
}

// QuotaSummary is the read-only host quota and optional spend telemetry
// returned by a quotaSource.
type QuotaSummary struct {
	AsOf  time.Time
	Cswap CswapQuotaDTO
	Spend *SpendSummaryDTO
}

type quotaSource interface {
	Quota(ctx context.Context, req QuotaRequest) (QuotaSummary, error)
}

// QuotaResponse is the wire DTO for GET /api/v1/quota. It exposes read-only
// cached host telemetry over HTTP/Tailscale so sandboxed clients never spawn
// local binaries or embed routing policy.
type QuotaResponse struct {
	SchemaVersion int              `json:"schema_version"`
	Daemon        DaemonDTO        `json:"daemon"`
	AsOf          string           `json:"as_of,omitempty"`
	Cswap         CswapQuotaDTO    `json:"cswap"`
	Spend         *SpendSummaryDTO `json:"spend,omitempty"`
}

// CswapQuotaDTO carries cached read-only multi-account Claude quota telemetry
// parsed from `cswap list --json`.
type CswapQuotaDTO struct {
	Available           bool              `json:"available"`
	Cached              bool              `json:"cached,omitempty"`
	AsOf                string            `json:"as_of,omitempty"`
	Note                string            `json:"note,omitempty"`
	ActiveAccountNumber int               `json:"active_account_number,omitempty"`
	Accounts            []CswapAccountDTO `json:"accounts"`
}

// CswapAccountDTO is one non-disabled account reported by `cswap list --json`.
type CswapAccountDTO struct {
	Number         int                    `json:"number,omitempty"`
	Alias          string                 `json:"alias,omitempty"`
	Email          string                 `json:"email,omitempty"`
	Active         bool                   `json:"active,omitempty"`
	Plan           string                 `json:"plan,omitempty"`
	PlanTier       string                 `json:"plan_tier,omitempty"`
	UsageStatus    string                 `json:"usage_status,omitempty"`
	UsageFetchedAt string                 `json:"usage_fetched_at,omitempty"`
	FiveHour       *CswapWindowDTO        `json:"five_hour,omitempty"`
	SevenDay       *CswapWindowDTO        `json:"seven_day,omitempty"`
	Scoped         []CswapScopedWindowDTO `json:"scoped,omitempty"`
}

// CswapWindowDTO carries the usage, reset, and pace projection fields reported
// by `cswap list --json` for one usage window.
type CswapWindowDTO struct {
	Pct                   *float64 `json:"pct,omitempty"`
	ResetsAt              string   `json:"resets_at,omitempty"`
	ExpectedPct           *float64 `json:"expected_pct,omitempty"`
	AheadOfPace           *bool    `json:"ahead_of_pace,omitempty"`
	WillLastToReset       *bool    `json:"will_last_to_reset,omitempty"`
	ProjectedExhaustionAt string   `json:"projected_exhaustion_at,omitempty"`
}

// CswapScopedWindowDTO is one model-scoped allowance window (e.g. Fable).
type CswapScopedWindowDTO struct {
	Name string `json:"name"`
	CswapWindowDTO
}

// SpendSummaryDTO carries optional long-TTL (>= 5m) historical token/cost spend
// collected offline via `ccusage --offline --json`.
type SpendSummaryDTO struct {
	Available    bool              `json:"available"`
	Cached       bool              `json:"cached,omitempty"`
	AsOf         string            `json:"as_of,omitempty"`
	TTLSeconds   int               `json:"ttl_seconds,omitempty"`
	Since        string            `json:"since,omitempty"`
	Note         string            `json:"note,omitempty"`
	TotalCostUSD float64           `json:"total_cost_usd"`
	TotalTokens  int64             `json:"total_tokens"`
	Harnesses    []HarnessSpendDTO `json:"harnesses"`
}

// HarnessSpendDTO is one harness's offline spend summary.
type HarnessSpendDTO struct {
	Harness             string          `json:"harness"`
	TotalCostUSD        float64         `json:"total_cost_usd"`
	TotalTokens         int64           `json:"total_tokens"`
	InputTokens         int64           `json:"input_tokens,omitempty"`
	OutputTokens        int64           `json:"output_tokens,omitempty"`
	CacheReadTokens     int64           `json:"cache_read_tokens,omitempty"`
	CacheCreationTokens int64           `json:"cache_creation_tokens,omitempty"`
	Days                []DailySpendDTO `json:"days,omitempty"`
}

// DailySpendDTO is one day's offline spend rollup inside a harness.
type DailySpendDTO struct {
	Date         string  `json:"date"`
	TotalCostUSD float64 `json:"total_cost_usd"`
	TotalTokens  int64   `json:"total_tokens"`
}

// NewQuotaResponse converts a QuotaSummary and daemon identity into the
// GET /api/v1/quota wire DTO, ensuring empty collections encode as [] rather
// than null.
func NewQuotaResponse(q QuotaSummary, id Daemon) QuotaResponse {
	cswap := q.Cswap
	if cswap.Accounts == nil {
		cswap.Accounts = []CswapAccountDTO{}
	}
	var spend *SpendSummaryDTO
	if q.Spend != nil {
		cp := *q.Spend
		if cp.Harnesses == nil {
			cp.Harnesses = []HarnessSpendDTO{}
		}
		spend = &cp
	}
	return QuotaResponse{
		SchemaVersion: SchemaVersion,
		Daemon:        daemonDTO(id),
		AsOf:          formatTime(q.AsOf),
		Cswap:         cswap,
		Spend:         spend,
	}
}

func parseSpendQuery(r *http.Request) bool {
	v := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("spend")))
	return v == "1" || v == "true" || v == "yes"
}

func (s *Server) handleQuota(w http.ResponseWriter, r *http.Request) {
	src, ok := s.source.(quotaSource)
	if !ok {
		writeAuthError(w, http.StatusServiceUnavailable, "quota_unavailable", ErrQuotaUnavailable.Error())
		return
	}
	q, err := src.Quota(r.Context(), QuotaRequest{IncludeSpend: parseSpendQuery(r)})
	if err != nil {
		writeAuthError(w, http.StatusServiceUnavailable, "quota_unavailable", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, NewQuotaResponse(q, s.source.Identity()))
}
