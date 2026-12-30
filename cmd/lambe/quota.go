package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/logging"
	"github.com/andrew-bierman/lambe/internal/ops"
	"github.com/andrew-bierman/lambe/internal/stateapi"
)

// defaultQuotaTimeout bounds each peer. It is longer than `lambe global`'s
// because a peer with a cold cache runs cswap and then ccusage to answer.
const defaultQuotaTimeout = 15 * time.Second

// quotaReport is `lambe quota --json` when peers are queried too.
type quotaReport struct {
	SchemaVersion int         `json:"schema_version"`
	Hosts         []quotaHost `json:"hosts"`
}

// quotaHost is one host's quota, or the error that kept it from being read.
type quotaHost struct {
	Host      string                   `json:"host"`
	Quota     *httpstate.QuotaResponse `json:"quota,omitempty"`
	Error     string                   `json:"error,omitempty"`
	ErrorKind string                   `json:"error_kind,omitempty"`
}

func runQuota(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("lambe quota", flag.ContinueOnError)
	configFile := fs.String("config", "", configFlagHelp)
	store := storeFlag(fs)
	asJSON := fs.Bool("json", false, "print quota as JSON")
	spend := fs.Bool("spend", false, "include offline ccusage spend")
	allPeers := fs.Bool("all-peers", false, "also query every configured peer")
	timeout := fs.Duration("timeout", defaultQuotaTimeout, "longest wait for each peer")
	var peers []stateapi.Peer
	fs.Func("peer", "also query this remote stateapi peer URL or NAME=URL (repeatable)", func(spec string) error {
		p, err := stateapi.ParsePeerSpec(spec)
		if err != nil {
			return err
		}
		peers = append(peers, p)
		return nil
	})
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	if *timeout <= 0 {
		return usageError{fmt.Errorf("--timeout must be positive, got %s", *timeout)}
	}
	cfg, path, err := loadConfig(*configFile)
	if err != nil {
		// Quota belongs to the host, so only a call that depends on the config
		// needs a valid one.
		if *configFile != "" || *store != "" || *allPeers {
			return err
		}
		cfg, path = nil, ""
	}
	if *allPeers {
		configured, err := loadConfiguredPeers(*configFile)
		if err != nil {
			return err
		}
		if len(configured) == 0 {
			return usageError{errors.New("no peers are configured: add them to global.peers or name one with --peer")}
		}
		// The configured entry wins for a URL given both ways: it has the token.
		peers = mergePeers(peers, configured)
	}
	svc, err := openQuotaOps(cfg, path, *store)
	if err != nil {
		return err
	}
	defer svc.Close()
	ctx, stop := signalStopContext(context.Background())
	defer stop()

	remotes := make(chan []quotaHost, 1)
	go func() { remotes <- queryQuotaPeers(ctx, peers, *spend, *timeout) }()
	local, err := svc.Quota(ctx, *spend)
	if err != nil {
		if ctx.Err() != nil {
			return errors.New("interrupted")
		}
		return err
	}
	hosts := append([]quotaHost{{Host: cmp.Or(local.Daemon.Machine, "local"), Quota: &local}}, <-remotes...)
	if ctx.Err() != nil {
		return errors.New("interrupted")
	}
	if *asJSON {
		if len(peers) == 0 {
			return writeJSONOut(out, local)
		}
		return writeJSONOut(out, quotaReport{SchemaVersion: httpstate.SchemaVersion, Hosts: hosts})
	}
	return printQuota(out, hosts)
}

// openQuotaOps is openOps for host telemetry: cfg may be nil, and a
// configuration with several stores needs no --store because any of their
// daemons reports the same host.
func openQuotaOps(cfg *config.Config, path, store string) (*ops.Service, error) {
	identity := &config.Config{}
	if cfg != nil {
		one, err := selectStore(cfg, store)
		if err != nil {
			return nil, err
		}
		cfg = one.Stores(os.Hostname)[0]
		identity = cfg
	}
	machine, actor := hostIdentity(identity)
	stateDir, source := daemon.ResolveStateDir()
	return ops.New(ops.Options{
		Config:         cfg,
		ConfigPath:     path,
		StateDir:       stateDir,
		StateDirSource: source,
		Machine:        machine,
		Actor:          actor,
		Version:        buildVersion().Version,
		Log:            logging.Default(),
	}), nil
}

func queryQuotaPeers(ctx context.Context, peers []stateapi.Peer, spend bool, timeout time.Duration) []quotaHost {
	results := stateapi.QueryPeerQuotas(ctx, peers, spend, timeout)
	hosts := make([]quotaHost, 0, len(results))
	for _, res := range results {
		host := quotaHost{Host: globalCell(stateapi.PeerDisplayName(res.Peer, httpstate.StatusResponse{Daemon: res.Quota.Daemon}))}
		if res.Err != nil {
			host.Error, host.ErrorKind = terminalText(quotaPeerError(res.Err)), res.Kind
		} else {
			quota := cleanRemoteQuota(res.Quota)
			host.Quota = &quota
		}
		hosts = append(hosts, host)
	}
	return hosts
}

// quotaPeerError explains the 404 of a daemon that predates the quota route.
func quotaPeerError(err error) string {
	var status *stateapi.StatusError
	if errors.As(err, &status) && status.Code == http.StatusNotFound {
		return "no quota route; the peer's lambe may be too old"
	}
	return err.Error()
}

// cleanRemoteQuota strips terminal control characters from another host's
// text, which a script may print straight from the JSON.
func cleanRemoteQuota(quota httpstate.QuotaResponse) httpstate.QuotaResponse {
	clean := func(texts ...*string) {
		for _, text := range texts {
			*text = terminalText(*text)
		}
	}
	window := func(w *httpstate.CswapWindowDTO) {
		if w != nil {
			clean(&w.ResetsAt, &w.ProjectedExhaustionAt)
		}
	}
	d := &quota.Daemon
	clean(&d.Identity, &d.Machine, &d.Version, &d.ConfigPath, &d.Actor)
	clean(&quota.AsOf, &quota.Cswap.AsOf, &quota.Cswap.Note)
	for i := range quota.Cswap.Accounts {
		a := &quota.Cswap.Accounts[i]
		clean(&a.Alias, &a.Email, &a.Plan, &a.PlanTier, &a.UsageStatus, &a.UsageFetchedAt)
		window(a.FiveHour)
		window(a.SevenDay)
		for j := range a.Scoped {
			clean(&a.Scoped[j].Name)
			window(&a.Scoped[j].CswapWindowDTO)
		}
	}
	if s := quota.Spend; s != nil {
		clean(&s.AsOf, &s.Since, &s.Note)
		for i := range s.Harnesses {
			clean(&s.Harnesses[i].Harness)
			for j := range s.Harnesses[i].Days {
				clean(&s.Harnesses[i].Days[j].Date)
			}
		}
	}
	return quota
}

// printQuota renders the account table, then a note per host without cswap
// data, then the spend table when any host reported spend.
func printQuota(out io.Writer, hosts []quotaHost) error {
	var rows, spend [][]string
	var notes, spendNotes []string
	for _, h := range hosts {
		host := globalCell(h.Host)
		if h.Quota == nil {
			rows = append(rows, []string{host, "-", "-", "-", "-", "-", "-", "unavailable: " + globalCell(h.Error)})
			continue
		}
		cswap := h.Quota.Cswap
		switch {
		case !cswap.Available:
			notes = append(notes, host+": cswap unavailable: "+cmp.Or(globalCell(cswap.Note), "no reason given"))
		case len(cswap.Accounts) == 0:
			notes = append(notes, host+": cswap has no enabled accounts")
		}
		for _, a := range cswap.Accounts {
			rows = append(rows, quotaAccountRow(host, cswap.ActiveAccountNumber, a))
		}
		s := h.Quota.Spend
		switch {
		case s == nil:
		case !s.Available:
			spendNotes = append(spendNotes, host+": spend unavailable: "+cmp.Or(globalCell(s.Note), "no reason given"))
		default:
			since := cmp.Or(globalCell(s.Since), "-")
			for _, hs := range s.Harnesses {
				spend = append(spend, []string{host, globalCell(hs.Harness), since, quotaUSD(hs.TotalCostUSD), strconv.FormatInt(hs.TotalTokens, 10)})
			}
			spend = append(spend, []string{host, "total", since, quotaUSD(s.TotalCostUSD), strconv.FormatInt(s.TotalTokens, 10)})
		}
	}
	if err := printQuotaSection(out, "HOST\tACCOUNT\tPLAN\t5H%\t5H RESET\t7D%\t7D RESET\tSTATUS", rows, notes); err != nil {
		return err
	}
	if len(spend) == 0 && len(spendNotes) == 0 {
		return nil
	}
	say(out, "\n")
	return printQuotaSection(out, "HOST\tHARNESS\tSINCE\tCOST\tTOKENS", spend, spendNotes)
}

func printQuotaSection(out io.Writer, header string, rows [][]string, notes []string) error {
	if len(rows) > 0 {
		tw := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
		say(tw, "%s\n", header)
		for _, row := range rows {
			for i, cell := range row {
				if i > 0 {
					say(tw, "\t")
				}
				say(tw, "%s", cell)
			}
			say(tw, "\n")
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	for _, note := range notes {
		if _, err := fmt.Fprintln(out, note); err != nil {
			return err
		}
	}
	return nil
}

func quotaAccountRow(host string, active int, a httpstate.CswapAccountDTO) []string {
	name := cmp.Or(globalCell(a.Alias), globalCell(a.Email), "#"+strconv.Itoa(a.Number))
	if a.Active || (active != 0 && a.Number == active) {
		name = "* " + name
	}
	fivePct, fiveReset := quotaWindowCells(a.FiveHour)
	sevenPct, sevenReset := quotaWindowCells(a.SevenDay)
	return []string{
		host, name, cmp.Or(globalCell(a.Plan), "-"),
		fivePct, fiveReset, sevenPct, sevenReset,
		cmp.Or(globalCell(a.UsageStatus), "-"),
	}
}

// quotaWindowCells formats how much of one usage window is used and when it
// resets.
func quotaWindowCells(w *httpstate.CswapWindowDTO) (pct, reset string) {
	if w == nil {
		return "-", "-"
	}
	pct = "-"
	if w.Pct != nil {
		pct = strconv.FormatFloat(math.Round(*w.Pct*10)/10, 'f', -1, 64)
	}
	return pct, cmp.Or(globalCell(w.ResetsAt), "-")
}

func quotaUSD(v float64) string { return "$" + strconv.FormatFloat(v, 'f', 2, 64) }
