package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/httpstate"
)

const quotaCswapJSON = `{"schemaVersion":1,"activeAccountNumber":2,"accounts":[
{"number":1,"alias":"personal","usageStatus":"ok","plan":{"label":"Max"},"usage":{"fiveHour":{"pct":12.54,"resetsAt":"2026-12-28T23:00:00Z"},"sevenDay":{"pct":57,"resetsAt":"2026-12-30T20:00:00Z"}}},
{"number":2,"email":"work@example.com","active":true}]}`

const quotaCCUsageJSON = `{"daily":[{"date":"2026-12-28","costUSD":3.25,"totalTokens":10000}]}`

// isolateQuota gives the command an empty home, config and state directory,
// and points cswap and ccusage at binaries that do not exist.
func isolateQuota(t *testing.T) (stateDir string) {
	t.Helper()
	isolatedConfigDir(t)
	stateDir = t.TempDir()
	t.Setenv("LAMBE_CONFIG", "")
	t.Setenv("LAMBE_STATE_DIR", stateDir)
	t.Setenv("LAMBE_MACHINE", "thisbox")
	missing := filepath.Join(t.TempDir(), "missing")
	t.Setenv("LAMBE_CSWAP_BIN", missing)
	t.Setenv("LAMBE_CCUSAGE_BIN", missing)
	return stateDir
}

// fakeQuotaCLI makes env name a script that prints body.
func fakeQuotaCLI(t *testing.T, env, body string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell script")
	}
	path := filepath.Join(t.TempDir(), "fake")
	script := "#!/bin/sh\ncat <<'EOF'\n" + body + "\nEOF\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil { //nolint:gosec // G306: the fake CLI must be executable
		t.Fatal(err)
	}
	t.Setenv(env, path)
}

func quotaCLI(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errb bytes.Buffer
	code = execute(append([]string{"quota"}, args...), strings.NewReader(""), &out, &errb)
	return code, out.String(), errb.String()
}

func quotaJSON(t *testing.T, into any, args ...string) string {
	t.Helper()
	code, out, errs := quotaCLI(t, append(args, "--json")...)
	if code != exitOK {
		t.Fatalf("%v: code=%d stderr=%q stdout=%q", args, code, errs, out)
	}
	if err := json.Unmarshal([]byte(out), into); err != nil {
		t.Fatalf("%v: invalid JSON %q: %v", args, out, err)
	}
	return out
}

// tableFields returns the whitespace-separated cells of the line holding want.
func tableFields(t *testing.T, table, want string) []string {
	t.Helper()
	for line := range strings.Lines(table) {
		if strings.Contains(line, want) {
			return strings.Fields(line)
		}
	}
	t.Fatalf("no line contains %q:\n%s", want, table)
	return nil
}

func servePeerQuota(t *testing.T, token string, quota httpstate.QuotaResponse) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token != "" && r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(httpstate.ErrorResponse{SchemaVersion: 1, Error: "unauthorized", Message: "bad token"})
			return
		}
		if r.URL.Path != "/api/v1/quota" {
			http.NotFound(w, r)
			return
		}
		resp := quota
		if r.URL.Query().Get("spend") != "1" {
			resp.Spend = nil
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func peerQuota(machine, alias string) httpstate.QuotaResponse {
	pct := 42.0
	return httpstate.QuotaResponse{
		SchemaVersion: httpstate.SchemaVersion,
		Daemon:        httpstate.DaemonDTO{PID: 7, Machine: machine},
		Cswap: httpstate.CswapQuotaDTO{
			Available: true,
			Accounts: []httpstate.CswapAccountDTO{{
				Number: 1, Alias: alias, Plan: "Max", UsageStatus: "ok",
				SevenDay: &httpstate.CswapWindowDTO{Pct: &pct, ResetsAt: "2026-12-30T20:00:00Z"},
			}},
		},
		Spend: &httpstate.SpendSummaryDTO{
			Available: true, Since: "2026-12-22", TotalCostUSD: 9.5, TotalTokens: 12345,
			Harnesses: []httpstate.HarnessSpendDTO{{Harness: "codex", TotalCostUSD: 9.5, TotalTokens: 12345}},
		},
	}
}

func TestQuotaHelpAndUsageExitCodes(t *testing.T) {
	code, out, errs := run(t, "quota", "--help")
	if code != exitOK || errs != "" || !strings.Contains(out, "examples:") {
		t.Fatalf("help: code=%d stderr=%q stdout=%q", code, errs, out)
	}
	_, specs := completionSpecs()
	for _, want := range []string{"--config", "--store", "--spend", "--peer", "--all-peers", "--timeout", "--json"} {
		if !strings.Contains(" "+flagNames(specs["quota"].flags)+" ", " "+want+" ") {
			t.Errorf("completion for quota lacks %s", want)
		}
	}
	for _, args := range [][]string{
		{"quota", "extra"},
		{"quota", "--nope"},
		{"quota", "--timeout", "0s"},
		{"quota", "--peer", "nzxt"},
		{"quota", "--peer", "=http://nzxt:8080"},
		{"quota", "--all-peers"},
		{"quota", "--store", "missing"},
	} {
		code, out, _ := run(t, args...)
		if code != exitUsage || out != "" {
			t.Errorf("%v: code=%d stdout=%q, want exit 2 and empty stdout", args, code, out)
		}
	}
}

type quotaLiveStub struct {
	*cliLiveStub
	summary httpstate.QuotaSummary
}

func (s *quotaLiveStub) Quota(_ context.Context, req httpstate.QuotaRequest) (httpstate.QuotaSummary, error) {
	summary := s.summary
	if !req.IncludeSpend {
		summary.Spend = nil
	}
	return summary, nil
}

func TestQuotaReadsLiveDaemon(t *testing.T) {
	stateDir := isolateQuota(t)
	// Two supervised stores: only the first has a daemon, and no --store is needed.
	cfgPath := filepath.Join(t.TempDir(), "lambe.yaml")
	yaml := "multiplex:\n  enable: true\ntrackers:\n" +
		"  - name: api\n    type: repo\n    path: " + quoteYAML(t.TempDir()) + "\n" +
		"  - name: web\n    type: repo\n    path: " + quoteYAML(t.TempDir()) + "\n"
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LAMBE_CONFIG", cfgPath)
	cfg, err := config.Load(config.Options{File: cfgPath})
	if err != nil {
		t.Fatal(err)
	}
	store := cfg.Stores(os.Hostname)[0]

	src := &quotaLiveStub{
		cliLiveStub: &cliLiveStub{identity: httpstate.Daemon{PID: 4242, Machine: "livebox"}},
		summary: httpstate.QuotaSummary{
			AsOf:  time.Date(2026, 12, 28, 20, 0, 0, 0, time.UTC),
			Cswap: httpstate.CswapQuotaDTO{Available: true, Cached: true, Accounts: []httpstate.CswapAccountDTO{{Number: 1, Alias: "live"}}},
			Spend: &httpstate.SpendSummaryDTO{Available: true, TotalCostUSD: 1.5},
		},
	}
	ln, err := httpstate.ListenLoopback()
	if err != nil {
		t.Fatal(err)
	}
	const testToken = "cli-quota-fixture" //nolint:gosec // G101: test fixture placeholder, not a credential
	srv := httpstate.New(src, ln)
	srv.Wrap(httpstate.BearerAuth(testToken, "127.0.0.1"))
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	go func() { _ = srv.Start() }()
	if err := daemon.WriteStateAPIDescriptor(daemon.StateAPIPath(stateDir, store), daemon.StateAPIDescriptor{
		SchemaVersion: daemon.StateAPIDescriptorSchemaVersion,
		Instance:      strings.TrimSuffix(daemon.InstanceLockName(store), ".lock"),
		Addr:          srv.Addr().String(),
		BearerToken:   testToken,
		PID:           os.Getpid(),
		StartedAt:     time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	var got httpstate.QuotaResponse
	raw := quotaJSON(t, &got)
	if got.Daemon.PID != 4242 || !got.Cswap.Cached || len(got.Cswap.Accounts) != 1 || got.Cswap.Accounts[0].Alias != "live" || got.Spend != nil {
		t.Fatalf("quota --json = %+v", got)
	}
	if strings.Contains(raw, testToken) {
		t.Fatal("quota --json leaked the bearer token")
	}
	got = httpstate.QuotaResponse{}
	quotaJSON(t, &got, "--spend")
	if got.Spend == nil || got.Spend.TotalCostUSD != 1.5 {
		t.Fatalf("quota --spend --json = %+v", got)
	}
	// The other store has no daemon, so the host is read directly.
	got = httpstate.QuotaResponse{}
	quotaJSON(t, &got, "--store", "web")
	if got.Daemon.PID != 0 || got.Cswap.Available {
		t.Fatalf("quota --store web --json = %+v", got)
	}
}

func TestQuotaOfflineTable(t *testing.T) {
	isolateQuota(t)
	fakeQuotaCLI(t, "LAMBE_CSWAP_BIN", quotaCswapJSON)
	fakeQuotaCLI(t, "LAMBE_CCUSAGE_BIN", quotaCCUsageJSON)

	code, out, errs := quotaCLI(t, "--spend")
	if code != exitOK || errs != "" {
		t.Fatalf("code=%d stderr=%q", code, errs)
	}
	for want, cells := range map[string]string{
		"ACCOUNT":          "HOST ACCOUNT PLAN 5H% 5H RESET 7D% 7D RESET STATUS",
		"personal":         "thisbox personal Max 12.5 2026-12-28T23:00:00Z 57 2026-12-30T20:00:00Z ok",
		"work@example.com": "thisbox * work@example.com - - - - - -",
	} {
		if got := strings.Join(tableFields(t, out, want), " "); got != cells {
			t.Errorf("row %q = %q, want %q", want, got, cells)
		}
	}
	// Every scanned harness gets the same fake answer: five times $3.25.
	if got := tableFields(t, out, "codex"); got[len(got)-2] != "$3.25" || got[len(got)-1] != "10000" {
		t.Errorf("codex spend row = %q", got)
	}
	if got := tableFields(t, out, "total"); got[len(got)-2] != "$16.25" || got[len(got)-1] != "50000" {
		t.Errorf("total spend row = %q", got)
	}

	code, out, _ = quotaCLI(t)
	if code != exitOK || strings.Contains(out, "HARNESS") {
		t.Errorf("without --spend: code=%d stdout=%q", code, out)
	}
}

func TestQuotaWithoutCswapOrLoadableConfig(t *testing.T) {
	isolateQuota(t)
	broken := filepath.Join(t.TempDir(), "broken.yaml")
	if err := os.WriteFile(broken, []byte("trackers: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LAMBE_CONFIG", broken)

	code, out, errs := quotaCLI(t, "--spend")
	if code != exitOK || errs != "" {
		t.Fatalf("code=%d stderr=%q", code, errs)
	}
	for _, want := range []string{"cswap unavailable: cswap not installed on host", "spend unavailable: ccusage not installed on host"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q:\n%s", want, out)
		}
	}
	var got httpstate.QuotaResponse
	quotaJSON(t, &got)
	if got.SchemaVersion != httpstate.SchemaVersion || got.Cswap.Available || got.Cswap.Accounts == nil {
		t.Fatalf("quota --json = %+v", got)
	}
	// A call that depends on the config still reports that it is broken.
	for _, args := range [][]string{{"--config", broken}, {"--all-peers"}, {"--store", "api"}} {
		if code, out, errs := quotaCLI(t, args...); code != exitFailure || out != "" || !strings.Contains(errs, "configuration invalid") {
			t.Errorf("%v: code=%d stdout=%q stderr=%q", args, code, out, errs)
		}
	}
}

func TestQuotaPeers(t *testing.T) {
	isolateQuota(t)
	healthy := servePeerQuota(t, "", peerQuota("nzxt", "personal"))
	locked := servePeerQuota(t, "other-token", peerQuota("nucbox", "hidden"))
	old := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(old.Close)
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	args := []string{"--peer", healthy, "--peer", "nucbox=" + locked, "--peer", "old=" + old.URL, "--peer", "macmini=" + gone.URL}

	var report quotaReport
	quotaJSON(t, &report, args...)
	if report.SchemaVersion != httpstate.SchemaVersion || len(report.Hosts) != 5 {
		t.Fatalf("report = %+v, want this host and 4 peers", report)
	}
	if h := report.Hosts[0]; h.Host != "thisbox" || h.Quota == nil {
		t.Errorf("local host = %+v", h)
	}
	if h := report.Hosts[1]; h.Host != "nzxt" || h.Error != "" || h.Quota == nil || h.Quota.Cswap.Accounts[0].Alias != "personal" {
		t.Errorf("healthy peer = %+v", h)
	}
	for i, want := range []struct{ host, kind, message string }{
		{"nucbox", "unauthorized", "401"},
		{"old", "failed", "too old"},
		{"macmini", "offline", "quota"},
	} {
		if h := report.Hosts[i+2]; h.Host != want.host || h.ErrorKind != want.kind || !strings.Contains(h.Error, want.message) || h.Quota != nil {
			t.Errorf("peer %s = %+v, want kind %s", want.host, h, want.kind)
		}
	}

	code, out, errs := quotaCLI(t, append(args, "--spend")...)
	if code != exitOK || errs != "" {
		t.Fatalf("code=%d stderr=%q", code, errs)
	}
	if got := strings.Join(tableFields(t, out, "personal"), " "); got != "nzxt personal Max - - 42 2026-12-30T20:00:00Z ok" {
		t.Errorf("healthy row = %q", got)
	}
	for _, host := range []string{"nucbox", "old", "macmini"} {
		if got := tableFields(t, out, host); len(got) < 8 || got[7] != "unavailable:" {
			t.Errorf("%s row = %q, want unavailable", host, got)
		}
	}
	if got := strings.Join(tableFields(t, out, "codex"), " "); got != "nzxt codex 2026-12-22 $9.50 12345" {
		t.Errorf("spend row = %q", got)
	}
}

func TestQuotaAllPeersUsesConfiguredToken(t *testing.T) {
	isolateQuota(t)
	const token = "configured-peer-fixture" //nolint:gosec // G101: test fixture placeholder, not a credential
	url := servePeerQuota(t, token, peerQuota("nucbox", "work"))
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("global:\n  peers:\n    - name: nucbox\n      url: "+url+"\n      token: "+token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Naming the same URL again neither repeats the host nor drops its token.
	for _, args := range [][]string{{"--all-peers"}, {"--all-peers", "--peer", url}} {
		var report quotaReport
		raw := quotaJSON(t, &report, append([]string{"--config", cfgPath}, args...)...)
		if len(report.Hosts) != 2 || report.Hosts[1].Host != "nucbox" || report.Hosts[1].Quota == nil {
			t.Fatalf("%v: report = %+v", args, report)
		}
		if strings.Contains(raw, token) {
			t.Fatalf("%v leaked the peer token", args)
		}
	}
	// Configured peers are asked only on request.
	var local httpstate.QuotaResponse
	quotaJSON(t, &local, "--config", cfgPath)
	if local.Daemon.Machine != "thisbox" {
		t.Fatalf("quota without --all-peers = %+v", local)
	}
}

func TestQuotaStripsTerminalEscapesFromPeers(t *testing.T) {
	isolateQuota(t)
	const evil = "\x1b]0;owned\x07\u202ename\nnext"
	quota := peerQuota(evil, evil)
	quota.Cswap.Accounts[0].Plan = evil
	quota.Cswap.Accounts[0].UsageStatus = evil
	quota.Cswap.Accounts[0].SevenDay.ResetsAt = evil
	quota.Cswap.Accounts[0].Scoped = []httpstate.CswapScopedWindowDTO{{Name: evil}}
	quota.Spend.Since = evil
	quota.Spend.Harnesses[0].Harness = evil
	down := peerQuota("down", "")
	down.Cswap = httpstate.CswapQuotaDTO{Note: evil}
	down.Spend = &httpstate.SpendSummaryDTO{Note: evil}
	args := []string{"--spend", "--peer", servePeerQuota(t, "", quota), "--peer", servePeerQuota(t, "", down)}

	code, out, _ := quotaCLI(t, args...)
	if code != exitOK || strings.ContainsAny(out, "\x1b\x07\u202e") {
		t.Fatalf("code=%d, table kept control characters: %q", code, out)
	}
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, "next") {
			t.Fatalf("a remote newline split a row:\n%s", out)
		}
	}
	var report quotaReport
	quotaJSON(t, &report, args...)
	decoded := new(strings.Builder)
	for _, h := range report.Hosts[1:] {
		a := h.Quota.Cswap.Accounts
		for _, account := range a {
			decoded.WriteString(account.Alias + account.Plan + account.UsageStatus + account.SevenDay.ResetsAt + account.Scoped[0].Name)
		}
		decoded.WriteString(h.Host + h.Quota.Daemon.Machine + h.Quota.Cswap.Note + h.Quota.Spend.Note + h.Quota.Spend.Since)
		for _, hs := range h.Quota.Spend.Harnesses {
			decoded.WriteString(hs.Harness)
		}
	}
	if strings.ContainsAny(decoded.String(), "\x1b\x07\u202e") {
		t.Fatalf("JSON kept control characters: %q", decoded)
	}
}
