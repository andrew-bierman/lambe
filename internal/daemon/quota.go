package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/andrew-bierman/lambe/internal/httpstate"
)

const (
	// DefaultCswapQuotaTTL caches `cswap list --json` reads so polling clients
	// never hammer cswap or upstream quota endpoints.
	DefaultCswapQuotaTTL = 30 * time.Second
	// MinSpendTTL enforces the >= 5 minute floor on offline ccusage scans.
	MinSpendTTL = 5 * time.Minute
	// DefaultSpendTTL is the default cache duration for offline ccusage spend.
	DefaultSpendTTL = 10 * time.Minute
	// defaultSpendLookbackDays bounds how many days of local logs ccusage scans.
	defaultSpendLookbackDays = 7

	cswapCmdTimeout          = 4 * time.Second
	ccusageCmdTimeout        = 6 * time.Second
	maxConcurrentSpendProbes = 4
	maxCswapBytes            = 512 << 10
	maxCCUsageBytes          = 1 << 20
	maxQuotaAccounts         = 64
	maxScopedWindows         = 16
	maxSpendDays             = 31
)

// defaultSpendHarnesses are the fast per-harness ccusage subcommands scanned
// offline when spend telemetry is requested.
var defaultSpendHarnesses = []string{"claude", "codex", "pi", "opencode", "gemini"}

// quotaEnvAllowlist is the scrubbed environment variable allowlist passed to
// read-only cswap and ccusage child processes.
var quotaEnvAllowlist = map[string]bool{
	"HOME":            true,
	"PATH":            true,
	"USER":            true,
	"XDG_CONFIG_HOME": true,
	"XDG_DATA_HOME":   true,
	"XDG_CACHE_HOME":  true,
	"XDG_STATE_HOME":  true,
	"TMPDIR":          true,
	"LANG":            true,
	"LC_ALL":          true,
}

// QuotaCmdRunner executes a bounded read-only host CLI command for quota/spend
// collection. Tests inject a fake runner so unit tests never touch real CLIs.
type QuotaCmdRunner func(ctx context.Context, bin string, args []string, maxOut int64) ([]byte, error)

// HostQuotaOptions configures HostQuotaCollector.
type HostQuotaOptions struct {
	CswapBin         string
	CCUsageBin       string
	CswapTTL         time.Duration
	SpendTTL         time.Duration
	SpendHarnesses   []string
	SpendLookbackDay int
	LookPath         func(string) (string, error)
	Runner           QuotaCmdRunner
	Now              func() time.Time
}

// HostQuotaCollector exposes read-only cached host quota (`cswap list --json`)
// and optional long-TTL offline spend (`ccusage <harness> daily --json --offline`)
// for GET /api/v1/quota. It never mutates credentials or routes work.
type HostQuotaCollector struct {
	cswapBin     string
	ccusageBin   string
	cswapTTL     time.Duration
	spendTTL     time.Duration
	harnesses    []string
	lookbackDays int
	lookPath     func(string) (string, error)
	run          QuotaCmdRunner
	now          func() time.Time

	mu          sync.Mutex
	cswapCached httpstate.CswapQuotaDTO
	cswapAt     time.Time
	cswapKnown  bool
	cswapFlight *cswapFlight

	spendCached httpstate.SpendSummaryDTO
	spendAt     time.Time
	spendKnown  bool
	spendFlight *spendFlight
}

type cswapFlight struct {
	done     chan struct{}
	cancel   context.CancelFunc
	waiters  int
	res      httpstate.CswapQuotaDTO
	canceled bool
}

type spendFlight struct {
	done     chan struct{}
	cancel   context.CancelFunc
	waiters  int
	res      httpstate.SpendSummaryDTO
	canceled bool
}

// NewHostQuotaCollector constructs a bounded, cached, singleflight collector.
// Any SpendTTL below MinSpendTTL (5m) is clamped up to MinSpendTTL.
func NewHostQuotaCollector(opts HostQuotaOptions) *HostQuotaCollector {
	cswapBin := strings.TrimSpace(opts.CswapBin)
	if cswapBin == "" {
		cswapBin = strings.TrimSpace(os.Getenv("LAMBE_CSWAP_BIN"))
	}
	if cswapBin == "" {
		cswapBin = "cswap"
	}
	ccusageBin := strings.TrimSpace(opts.CCUsageBin)
	if ccusageBin == "" {
		ccusageBin = strings.TrimSpace(os.Getenv("LAMBE_CCUSAGE_BIN"))
	}
	if ccusageBin == "" {
		ccusageBin = "ccusage"
	}
	cswapTTL := opts.CswapTTL
	if cswapTTL <= 0 {
		cswapTTL = DefaultCswapQuotaTTL
	}
	spendTTL := opts.SpendTTL
	if spendTTL <= 0 {
		spendTTL = DefaultSpendTTL
	}
	if spendTTL < MinSpendTTL {
		spendTTL = MinSpendTTL
	}
	harnesses := make([]string, 0, len(opts.SpendHarnesses))
	seen := map[string]bool{}
	for _, h := range opts.SpendHarnesses {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" || seen[h] || !validHarnessToken(h) {
			continue
		}
		seen[h] = true
		harnesses = append(harnesses, h)
	}
	if len(harnesses) == 0 {
		harnesses = append([]string(nil), defaultSpendHarnesses...)
	}
	lookback := opts.SpendLookbackDay
	if lookback <= 0 {
		lookback = defaultSpendLookbackDays
	}
	lookPath := opts.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	runner := opts.Runner
	if runner == nil {
		runner = runQuotaCommand
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &HostQuotaCollector{
		cswapBin:     cswapBin,
		ccusageBin:   ccusageBin,
		cswapTTL:     cswapTTL,
		spendTTL:     spendTTL,
		harnesses:    harnesses,
		lookbackDays: lookback,
		lookPath:     lookPath,
		run:          runner,
		now:          nowFn,
	}
}

func validHarnessToken(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

// Read returns cached cswap quota telemetry and, when req.IncludeSpend is true,
// the long-TTL offline ccusage spend summary. Both probes execute concurrently
// when spend is requested so cold reads pay max(cswap, ccusage) instead of their sum.
func (c *HostQuotaCollector) Read(ctx context.Context, req httpstate.QuotaRequest) (httpstate.QuotaSummary, error) {
	if err := ctx.Err(); err != nil {
		return httpstate.QuotaSummary{}, err
	}
	if !req.IncludeSpend {
		cswap := c.readCswap(ctx)
		return httpstate.QuotaSummary{
			AsOf:  c.now().UTC(),
			Cswap: cswap,
		}, nil
	}
	var (
		wg    sync.WaitGroup
		cswap httpstate.CswapQuotaDTO
		spend httpstate.SpendSummaryDTO
	)
	wg.Go(func() { cswap = c.readCswap(ctx) })
	wg.Go(func() { spend = c.readSpend(ctx) })
	wg.Wait()
	return httpstate.QuotaSummary{
		AsOf:  c.now().UTC(),
		Cswap: cswap,
		Spend: &spend,
	}, nil
}

func (c *HostQuotaCollector) readCswap(ctx context.Context) httpstate.CswapQuotaDTO {
	for {
		now := c.now()
		c.mu.Lock()
		if c.cswapKnown && now.Sub(c.cswapAt) < c.cswapTTL {
			cached := cloneCswapDTO(c.cswapCached)
			cached.Cached = true
			c.mu.Unlock()
			return cached
		}
		wait := c.cswapFlight
		if wait != nil {
			wait.waiters++
			c.mu.Unlock()
		} else {
			flightCtx, flightCancel := context.WithCancel(context.WithoutCancel(ctx))
			owned := &cswapFlight{done: make(chan struct{}), cancel: flightCancel, waiters: 1}
			c.cswapFlight = owned
			wait = owned
			c.mu.Unlock()

			go func() {
				defer flightCancel()
				res := c.probeCswap(flightCtx)
				canceled := flightCtx.Err() != nil

				c.mu.Lock()
				if !canceled {
					c.cswapCached = cloneCswapDTO(res)
					c.cswapAt = c.now()
					c.cswapKnown = true
				}
				if c.cswapFlight == owned {
					c.cswapFlight = nil
				}
				owned.res = cloneCswapDTO(res)
				owned.canceled = canceled
				close(owned.done)
				c.mu.Unlock()
			}()
		}

		select {
		case <-wait.done:
			if wait.canceled && ctx.Err() == nil {
				continue
			}
			return cloneCswapDTO(wait.res)
		case <-ctx.Done():
			c.mu.Lock()
			wait.waiters--
			if wait.waiters == 0 {
				if c.cswapFlight == wait {
					c.cswapFlight = nil
				}
				wait.cancel()
			}
			c.mu.Unlock()
			return httpstate.CswapQuotaDTO{
				Available: false,
				Note:      "cswap quota read canceled",
				Accounts:  []httpstate.CswapAccountDTO{},
			}
		}
	}
}

func (c *HostQuotaCollector) probeCswap(ctx context.Context) httpstate.CswapQuotaDTO {
	asOf := c.now().UTC().Format(time.RFC3339)
	empty := func(note string) httpstate.CswapQuotaDTO {
		return httpstate.CswapQuotaDTO{
			Available: false,
			AsOf:      asOf,
			Note:      sanitizeQuotaText(note, 160),
			Accounts:  []httpstate.CswapAccountDTO{},
		}
	}
	bin, err := c.lookPath(c.cswapBin)
	if err != nil {
		return empty("cswap not installed on host")
	}
	runCtx, cancel := context.WithTimeout(ctx, cswapCmdTimeout)
	defer cancel()
	raw, err := c.run(runCtx, bin, []string{"list", "--json"}, maxCswapBytes)
	if err != nil {
		return empty("cswap list failed: " + err.Error())
	}
	dto, err := ParseCswapList(raw, c.now())
	if err != nil {
		return empty("cswap list output invalid: " + err.Error())
	}
	return dto
}

func (c *HostQuotaCollector) readSpend(ctx context.Context) httpstate.SpendSummaryDTO {
	for {
		now := c.now()
		c.mu.Lock()
		if c.spendKnown && now.Sub(c.spendAt) < c.spendTTL {
			cached := cloneSpendDTO(c.spendCached)
			cached.Cached = true
			c.mu.Unlock()
			return cached
		}
		wait := c.spendFlight
		if wait != nil {
			wait.waiters++
			c.mu.Unlock()
		} else {
			flightCtx, flightCancel := context.WithCancel(context.WithoutCancel(ctx))
			owned := &spendFlight{done: make(chan struct{}), cancel: flightCancel, waiters: 1}
			c.spendFlight = owned
			wait = owned
			c.mu.Unlock()

			go func() {
				defer flightCancel()
				res := c.probeSpend(flightCtx)
				canceled := flightCtx.Err() != nil

				c.mu.Lock()
				if !canceled {
					c.spendCached = cloneSpendDTO(res)
					c.spendAt = c.now()
					c.spendKnown = true
				}
				if c.spendFlight == owned {
					c.spendFlight = nil
				}
				owned.res = cloneSpendDTO(res)
				owned.canceled = canceled
				close(owned.done)
				c.mu.Unlock()
			}()
		}

		select {
		case <-wait.done:
			if wait.canceled && ctx.Err() == nil {
				continue
			}
			return cloneSpendDTO(wait.res)
		case <-ctx.Done():
			c.mu.Lock()
			wait.waiters--
			if wait.waiters == 0 {
				if c.spendFlight == wait {
					c.spendFlight = nil
				}
				wait.cancel()
			}
			c.mu.Unlock()
			return httpstate.SpendSummaryDTO{
				Available:  false,
				TTLSeconds: int(c.spendTTL.Seconds()),
				Note:       "ccusage spend read canceled",
				Harnesses:  []httpstate.HarnessSpendDTO{},
			}
		}
	}
}

type spendProbeSlot struct {
	ok      bool
	hasData bool
	dto     httpstate.HarnessSpendDTO
	errMsg  string
}

func (c *HostQuotaCollector) probeSpend(ctx context.Context) httpstate.SpendSummaryDTO {
	now := c.now().UTC()
	sinceTime := now.AddDate(0, 0, -(c.lookbackDays - 1))
	sinceArg := sinceTime.Format("20060102")
	sinceISO := sinceTime.Format("2006-01-02")
	base := httpstate.SpendSummaryDTO{
		Available:  false,
		AsOf:       now.Format(time.RFC3339),
		TTLSeconds: int(c.spendTTL.Seconds()),
		Since:      sinceISO,
		Harnesses:  []httpstate.HarnessSpendDTO{},
	}
	bin, err := c.lookPath(c.ccusageBin)
	if err != nil {
		base.Note = "ccusage not installed on host"
		return base
	}
	slots := make([]spendProbeSlot, len(c.harnesses))
	sem := make(chan struct{}, max(1, min(len(c.harnesses), maxConcurrentSpendProbes)))
	var wg sync.WaitGroup
	for i, h := range c.harnesses {
		idx, harness := i, h
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				slots[idx].errMsg = harness + ": " + sanitizeQuotaText(ctx.Err().Error(), 100)
				return
			}
			runCtx, cancel := context.WithTimeout(ctx, ccusageCmdTimeout)
			defer cancel()
			args := []string{harness, "daily", "--json", "--since", sinceArg, "--offline"}
			raw, rerr := c.run(runCtx, bin, args, maxCCUsageBytes)
			if rerr != nil {
				slots[idx].errMsg = harness + ": " + sanitizeQuotaText(rerr.Error(), 100)
				return
			}
			hs, perr := ParseCCUsageDaily(harness, raw)
			if perr != nil {
				slots[idx].errMsg = harness + ": " + sanitizeQuotaText(perr.Error(), 100)
				return
			}
			slots[idx].ok = true
			if hs.TotalTokens > 0 || hs.TotalCostUSD > 0 || len(hs.Days) > 0 {
				slots[idx].hasData = true
				slots[idx].dto = hs
			}
		})
	}
	wg.Wait()
	results := make([]httpstate.HarnessSpendDTO, 0, len(c.harnesses))
	var anyOK bool
	var firstErr string
	for _, slot := range slots {
		if slot.ok {
			anyOK = true
			if slot.hasData {
				results = append(results, slot.dto)
			}
		} else if firstErr == "" && slot.errMsg != "" {
			firstErr = slot.errMsg
		}
	}
	if !anyOK {
		if firstErr != "" {
			base.Note = "ccusage offline scan failed: " + firstErr
		} else {
			base.Note = "ccusage returned no harness data"
		}
		return base
	}
	sort.Slice(results, func(i, j int) bool { return results[i].Harness < results[j].Harness })
	var totalCost float64
	var totalTokens int64
	for _, h := range results {
		totalCost += h.TotalCostUSD
		totalTokens += h.TotalTokens
	}
	base.Available = true
	base.TotalCostUSD = roundUSD(totalCost)
	base.TotalTokens = totalTokens
	base.Harnesses = results
	return base
}

type rawCswapWindow struct {
	Name                  string   `json:"name"`
	Pct                   *float64 `json:"pct"`
	ResetsAt              string   `json:"resetsAt"`
	ExpectedPct           *float64 `json:"expectedPct"`
	AheadOfPace           *bool    `json:"aheadOfPace"`
	WillLastToReset       *bool    `json:"willLastToReset"`
	ProjectedExhaustionAt string   `json:"projectedExhaustionAt"`
}

type rawCswapUsage struct {
	FiveHour *rawCswapWindow  `json:"fiveHour"`
	SevenDay *rawCswapWindow  `json:"sevenDay"`
	Scoped   []rawCswapWindow `json:"scoped"`
}

type rawCswapPlan struct {
	Label           string `json:"label"`
	PlanDisplayName string `json:"planDisplayName"`
	Tier            string `json:"tier"`
}

type rawCswapAccount struct {
	Number         int            `json:"number"`
	Email          string         `json:"email"`
	Alias          string         `json:"alias"`
	Active         bool           `json:"active"`
	Disabled       bool           `json:"disabled"`
	UsageStatus    string         `json:"usageStatus"`
	Usage          *rawCswapUsage `json:"usage"`
	Plan           rawCswapPlan   `json:"plan"`
	UsageFetchedAt string         `json:"usageFetchedAt"`
}

type rawCswapList struct {
	SchemaVersion       int               `json:"schemaVersion"`
	ActiveAccountNumber int               `json:"activeAccountNumber"`
	Accounts            []rawCswapAccount `json:"accounts"`
}

// ParseCswapList decodes `cswap list --json` (schemaVersion 1) preserving all
// pace and reset projection fields for read-only HTTP exposure.
func ParseCswapList(raw []byte, now time.Time) (httpstate.CswapQuotaDTO, error) {
	var list rawCswapList
	if err := json.Unmarshal(raw, &list); err != nil {
		return httpstate.CswapQuotaDTO{}, err
	}
	if list.SchemaVersion != 0 && list.SchemaVersion != 1 {
		return httpstate.CswapQuotaDTO{}, fmt.Errorf("unsupported schemaVersion %d", list.SchemaVersion)
	}
	accounts := make([]httpstate.CswapAccountDTO, 0, min(len(list.Accounts), maxQuotaAccounts))
	for _, a := range list.Accounts {
		if a.Disabled {
			continue
		}
		if len(accounts) >= maxQuotaAccounts {
			break
		}
		dto := httpstate.CswapAccountDTO{
			Number:         a.Number,
			Alias:          sanitizeQuotaText(a.Alias, 64),
			Email:          sanitizeQuotaText(a.Email, 128),
			Active:         a.Active,
			Plan:           sanitizeQuotaText(firstNonEmpty(a.Plan.Label, a.Plan.PlanDisplayName, a.Plan.Tier), 64),
			PlanTier:       sanitizeQuotaText(a.Plan.Tier, 64),
			UsageStatus:    sanitizeQuotaText(a.UsageStatus, 32),
			UsageFetchedAt: normalizeTimestamp(a.UsageFetchedAt),
		}
		if a.Usage != nil {
			dto.FiveHour = convertCswapWindow(a.Usage.FiveHour)
			dto.SevenDay = convertCswapWindow(a.Usage.SevenDay)
			for _, sc := range a.Usage.Scoped {
				if len(dto.Scoped) >= maxScopedWindows {
					break
				}
				w := convertCswapWindow(&sc)
				name := sanitizeQuotaText(sc.Name, 64)
				if w == nil || name == "" {
					continue
				}
				dto.Scoped = append(dto.Scoped, httpstate.CswapScopedWindowDTO{
					Name:           name,
					CswapWindowDTO: *w,
				})
			}
		}
		accounts = append(accounts, dto)
	}
	return httpstate.CswapQuotaDTO{
		Available:           true,
		AsOf:                now.UTC().Format(time.RFC3339),
		ActiveAccountNumber: list.ActiveAccountNumber,
		Accounts:            accounts,
	}, nil
}

func convertCswapWindow(w *rawCswapWindow) *httpstate.CswapWindowDTO {
	if w == nil {
		return nil
	}
	out := &httpstate.CswapWindowDTO{
		Pct:                   cloneFloatPtr(w.Pct),
		ResetsAt:              normalizeTimestamp(w.ResetsAt),
		ExpectedPct:           cloneFloatPtr(w.ExpectedPct),
		AheadOfPace:           cloneBoolPtr(w.AheadOfPace),
		WillLastToReset:       cloneBoolPtr(w.WillLastToReset),
		ProjectedExhaustionAt: normalizeTimestamp(w.ProjectedExhaustionAt),
	}
	if out.Pct == nil && out.ResetsAt == "" && out.ExpectedPct == nil && out.AheadOfPace == nil &&
		out.WillLastToReset == nil && out.ProjectedExhaustionAt == "" {
		return nil
	}
	return out
}

type rawCCUsageDay struct {
	Date                string   `json:"date"`
	Period              string   `json:"period"`
	TotalCost           *float64 `json:"totalCost"`
	CostUSD             *float64 `json:"costUSD"`
	TotalTokens         int64    `json:"totalTokens"`
	InputTokens         int64    `json:"inputTokens"`
	OutputTokens        int64    `json:"outputTokens"`
	CacheReadTokens     int64    `json:"cacheReadTokens"`
	CacheCreationTokens int64    `json:"cacheCreationTokens"`
}

type rawCCUsageTotals struct {
	TotalCost           *float64 `json:"totalCost"`
	CostUSD             *float64 `json:"costUSD"`
	TotalTokens         int64    `json:"totalTokens"`
	InputTokens         int64    `json:"inputTokens"`
	OutputTokens        int64    `json:"outputTokens"`
	CacheReadTokens     int64    `json:"cacheReadTokens"`
	CacheCreationTokens int64    `json:"cacheCreationTokens"`
}

type rawCCUsageDaily struct {
	Daily  []rawCCUsageDay   `json:"daily"`
	Totals *rawCCUsageTotals `json:"totals"`
}

// ParseCCUsageDaily decodes `ccusage <harness> daily --json --offline` into a
// bounded HarnessSpendDTO.
func ParseCCUsageDaily(harness string, raw []byte) (httpstate.HarnessSpendDTO, error) {
	var doc rawCCUsageDaily
	if err := json.Unmarshal(raw, &doc); err != nil {
		return httpstate.HarnessSpendDTO{}, err
	}
	out := httpstate.HarnessSpendDTO{Harness: sanitizeQuotaText(harness, 32)}
	for _, d := range doc.Daily {
		if len(out.Days) >= maxSpendDays {
			break
		}
		date := sanitizeQuotaText(firstNonEmpty(d.Date, d.Period), 32)
		cost := firstFloat(d.TotalCost, d.CostUSD)
		tokens := max(int64(0), d.TotalTokens)
		if tokens == 0 {
			tokens = max(int64(0), d.InputTokens) + max(int64(0), d.OutputTokens) +
				max(int64(0), d.CacheReadTokens) + max(int64(0), d.CacheCreationTokens)
		}
		out.TotalCostUSD += cost
		out.TotalTokens += tokens
		out.InputTokens += max(int64(0), d.InputTokens)
		out.OutputTokens += max(int64(0), d.OutputTokens)
		out.CacheReadTokens += max(int64(0), d.CacheReadTokens)
		out.CacheCreationTokens += max(int64(0), d.CacheCreationTokens)
		if date != "" {
			out.Days = append(out.Days, httpstate.DailySpendDTO{
				Date:         date,
				TotalCostUSD: roundUSD(cost),
				TotalTokens:  tokens,
			})
		}
	}
	if len(doc.Daily) == 0 && doc.Totals != nil {
		out.TotalCostUSD = firstFloat(doc.Totals.TotalCost, doc.Totals.CostUSD)
		out.TotalTokens = max(int64(0), doc.Totals.TotalTokens)
		out.InputTokens = max(int64(0), doc.Totals.InputTokens)
		out.OutputTokens = max(int64(0), doc.Totals.OutputTokens)
		out.CacheReadTokens = max(int64(0), doc.Totals.CacheReadTokens)
		out.CacheCreationTokens = max(int64(0), doc.Totals.CacheCreationTokens)
	}
	out.TotalCostUSD = roundUSD(out.TotalCostUSD)
	return out, nil
}

func runQuotaCommand(ctx context.Context, bin string, args []string, maxOut int64) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...) // #nosec G204 -- fixed read-only argv against configured host CLI
	cmd.Env = scrubbedQuotaEnv(os.Environ())
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &stdout, limit: maxOut}
	cmd.Stderr = &limitedWriter{w: &stderr, limit: 4096}
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, errors.New(sanitizeQuotaText(msg, 120))
		}
		return nil, err
	}
	if int64(stdout.Len()) >= maxOut {
		return nil, fmt.Errorf("output exceeded %d bytes", maxOut)
	}
	return stdout.Bytes(), nil
}

type limitedWriter struct {
	w     io.Writer
	limit int64
	n     int64
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.n >= l.limit {
		return len(p), nil
	}
	rem := l.limit - l.n
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := l.w.Write(p)
	l.n += int64(n)
	return len(p), err
}

func scrubbedQuotaEnv(environ []string) []string {
	out := make([]string, 0, len(quotaEnvAllowlist))
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if ok && quotaEnvAllowlist[k] {
			out = append(out, kv)
		}
	}
	return out
}

func normalizeTimestamp(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return ""
}

func sanitizeQuotaText(s string, maxRunes int) string {
	var b strings.Builder
	b.Grow(len(s))
	n := 0
	for _, r := range strings.TrimSpace(s) {
		if r == '\n' || r == '\r' || r == '\t' {
			r = ' '
		} else if unicode.IsControl(r) {
			continue
		}
		if maxRunes > 0 && n >= maxRunes {
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func firstFloat(vals ...*float64) float64 {
	for _, v := range vals {
		if v != nil && !math.IsNaN(*v) && !math.IsInf(*v, 0) && *v >= 0 {
			return *v
		}
	}
	return 0
}

func roundUSD(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return math.Round(v*1e6) / 1e6
}

func cloneFloatPtr(v *float64) *float64 {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
		return nil
	}
	cp := *v
	return &cp
}

func cloneBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func cloneWindowDTO(w *httpstate.CswapWindowDTO) *httpstate.CswapWindowDTO {
	if w == nil {
		return nil
	}
	return &httpstate.CswapWindowDTO{
		Pct:                   cloneFloatPtr(w.Pct),
		ResetsAt:              w.ResetsAt,
		ExpectedPct:           cloneFloatPtr(w.ExpectedPct),
		AheadOfPace:           cloneBoolPtr(w.AheadOfPace),
		WillLastToReset:       cloneBoolPtr(w.WillLastToReset),
		ProjectedExhaustionAt: w.ProjectedExhaustionAt,
	}
}

func cloneCswapDTO(in httpstate.CswapQuotaDTO) httpstate.CswapQuotaDTO {
	out := in
	out.Accounts = make([]httpstate.CswapAccountDTO, len(in.Accounts))
	for i, a := range in.Accounts {
		cp := a
		cp.FiveHour = cloneWindowDTO(a.FiveHour)
		cp.SevenDay = cloneWindowDTO(a.SevenDay)
		if len(a.Scoped) > 0 {
			cp.Scoped = make([]httpstate.CswapScopedWindowDTO, len(a.Scoped))
			for j, sc := range a.Scoped {
				cp.Scoped[j] = httpstate.CswapScopedWindowDTO{
					Name:           sc.Name,
					CswapWindowDTO: *cloneWindowDTO(&sc.CswapWindowDTO),
				}
			}
		}
		out.Accounts[i] = cp
	}
	return out
}

func cloneSpendDTO(in httpstate.SpendSummaryDTO) httpstate.SpendSummaryDTO {
	out := in
	out.Harnesses = make([]httpstate.HarnessSpendDTO, len(in.Harnesses))
	for i, h := range in.Harnesses {
		cp := h
		if len(h.Days) > 0 {
			cp.Days = append([]httpstate.DailySpendDTO(nil), h.Days...)
		}
		out.Harnesses[i] = cp
	}
	return out
}
