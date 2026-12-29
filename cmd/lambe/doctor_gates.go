package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/gate"
)

// gateToolsCheck names the report line for the programs completion gates run.
const gateToolsCheck = "gate-tools"

// ghAuthTimeout bounds the gh login probe, which only reads local credentials.
const ghAuthTimeout = 5 * time.Second

// gateNeeds lists the programs one store's gates start on the daemon's
// machine. Shell gates are not listed: their command is free text.
type gateNeeds struct {
	// gh reports a gh:run or gh:pr gate.
	gh bool
	// reviewers holds the distinct executables of the review gates.
	reviewers []string
	// invalid holds review gates whose command names no executable.
	invalid []error
}

func (n gateNeeds) review() bool { return len(n.reviewers)+len(n.invalid) > 0 }

// storeGates returns every gate the store's runs are judged by: each route's
// completion gates and those of its stages. A store whose gates cannot be
// loaded returns none, because the gates and workflow checks report why.
func storeGates(cfg *config.Config) []gate.Spec {
	if len(cfg.Trackers) == 0 {
		return nil
	}
	_, plans, err := planRuns(cfg)
	if err != nil {
		return nil
	}
	var specs []gate.Spec
	for _, plan := range plans {
		route := plan.Gates
		if route == nil {
			route, _ = gate.LoadDir(cfg.Trackers[0].FormulasDir()) // the gates check reports any error
		}
		specs = append(specs, route...)
		for _, stage := range plan.Stages {
			var staged []gate.Spec
			if len(stage.GateSpec) > 0 && json.Unmarshal(stage.GateSpec, &staged) == nil {
				specs = append(specs, staged...)
			}
		}
	}
	return specs
}

// neededGateTools collects what the store's gh and review gates run.
func neededGateTools(cfg *config.Config) gateNeeds {
	var needs gateNeeds
	for _, spec := range storeGates(cfg) {
		switch spec.Config.Kind {
		case gate.KindGhRun, gate.KindGhPr:
			needs.gh = true
		case gate.KindReview:
			bin, err := reviewerExecutable(spec.Config)
			if err != nil {
				needs.invalid = append(needs.invalid, fmt.Errorf("gate %s: %w", spec.Name, err))
			} else if !slices.Contains(needs.reviewers, bin) {
				needs.reviewers = append(needs.reviewers, bin)
			}
		default:
		}
	}
	return needs
}

// reviewerExecutable returns the program a review gate starts: the first word
// of its command when it sets one, otherwise the reviewer's own CLI.
func reviewerExecutable(cfg gate.Config) (string, error) {
	var command []string
	if raw := strings.TrimSpace(cfg.Command); raw != "" {
		command = []string{firstWord(raw)}
	}
	resolved, err := gate.BuildReviewCommand(cfg.Reviewer.Name, cfg.Reviewer.Model, command)
	if err != nil {
		return "", err
	}
	return resolved.Argv[0], nil
}

// firstWord returns the first word of a trimmed command string under the
// quoting rules review gates use: single and double quotes, and backslash
// escapes outside single quotes.
func firstWord(command string) string {
	var word strings.Builder
	var quote rune
	escaped := false
	for _, r := range command {
		switch {
		case escaped:
			word.WriteRune(r)
			escaped = false
		case r == '\\' && quote != '\'':
			escaped = true
		case quote != 0 && r == quote:
			quote = 0
		case quote == 0 && (r == '\'' || r == '"'):
			quote = r
		case quote == 0 && strings.ContainsRune(" \t\r\n", r):
			return word.String()
		default:
			word.WriteRune(r)
		}
	}
	return word.String()
}

// checkGateTools reports whether the programs gh and review gates need exist
// here. Such a gate can never pass without them, so finished work loops until
// it needs a human. Stores with neither kind of gate add no line. unitPATH is
// the installed service's PATH, or empty when there is none to compare.
func checkGateTools(ctx context.Context, e doctorEnv, unitPATH string, stores []*config.Config) []checkResult {
	needs := map[*config.Config]gateNeeds{}
	var affected []*config.Config
	for _, store := range stores {
		if n := neededGateTools(store); n.gh || n.review() {
			needs[store] = n
			affected = append(affected, store)
		}
	}
	if len(affected) == 0 {
		return nil
	}
	// Every store uses the same gh and login, so one probe serves them all.
	gh := sync.OnceValue(func() []checkResult { return checkGH(ctx, e, unitPATH) })
	rs := checkStores(affected, func(store *config.Config) []checkResult {
		n := needs[store]
		var all []checkResult
		if n.gh {
			all = append(all, gh()...)
		}
		if n.review() {
			all = append(all, checkReviewers(e, unitPATH, store, n)...)
		}
		return mergeGateTools(all)
	})
	if len(affected) == 1 && len(stores) > 1 {
		// checkStores names stores only when it was given several.
		for i := range rs {
			rs[i].Detail = affected[0].Store + ": " + rs[i].Detail
		}
	}
	return rs
}

// mergeGateTools keeps only the problems, or joins the passing tools into one
// line when there are none.
func mergeGateTools(all []checkResult) []checkResult {
	var problems []checkResult
	var found []string
	for _, r := range all {
		if r.Status == statusOK {
			found = append(found, r.Detail)
		} else {
			problems = append(problems, r)
		}
	}
	if len(problems) > 0 {
		return problems
	}
	return []checkResult{{Name: gateToolsCheck, Status: statusOK, Detail: strings.Join(found, "; ")}}
}

// checkGH checks the CLI behind gh:run and gh:pr gates. A missing login is
// only a warning: the service may get GH_TOKEN from an environment this shell
// does not have.
func checkGH(ctx context.Context, e doctorEnv, unitPATH string) []checkResult {
	bin, err := e.lookPath("gh")
	if err != nil {
		return []checkResult{{
			Name: gateToolsCheck, Status: statusFail,
			Detail: "gh:run and gh:pr gates need gh, which is not on PATH, so they can never pass",
			Fix:    "install gh on the daemon's machine; gh gates run there, not on worker hosts",
		}}
	}
	var rs []checkResult
	if r, ok := missingFromUnit("gh", unitPATH); ok {
		rs = append(rs, r)
	}
	if e.ghAuth != nil {
		probe, cancel := context.WithTimeout(ctx, ghAuthTimeout)
		defer cancel()
		if err := e.ghAuth(probe, bin); err != nil {
			r := checkResult{Name: gateToolsCheck, Status: statusWarn}
			if errors.Is(probe.Err(), context.DeadlineExceeded) {
				r.Detail = fmt.Sprintf("%s auth token did not answer within %s, so the login behind gh gates is unknown", bin, ghAuthTimeout)
				r.Fix = "check that `gh auth status` works"
			} else {
				r.Detail = fmt.Sprintf("gh:run and gh:pr gates need a GitHub login, and %s has none (%v)", bin, err)
				r.Fix = "run `gh auth login` as the daemon's user, or set GH_TOKEN in the daemon's environment"
			}
			rs = append(rs, r)
		}
	}
	if len(rs) == 0 {
		rs = append(rs, checkResult{Name: gateToolsCheck, Status: statusOK, Detail: "gh at " + bin})
	}
	return rs
}

// checkReviewers checks the CLIs review gates start.
func checkReviewers(e doctorEnv, unitPATH string, cfg *config.Config, needs gateNeeds) []checkResult {
	if !runsLocally(cfg) {
		return []checkResult{{
			Name: gateToolsCheck, Status: statusFail,
			Detail: "review gates run only in workspaces on the daemon's machine, but worker.local is false, so they can never pass",
			Fix:    "set worker.local: true, or use another gate for work on worker hosts",
		}}
	}
	var rs []checkResult
	for _, err := range needs.invalid {
		rs = append(rs, checkResult{
			Name: gateToolsCheck, Status: statusFail, Detail: err.Error(),
			Fix: "correct the gate's `command`, or remove it to use the reviewer's own CLI",
		})
	}
	for _, name := range needs.reviewers {
		if filepath.Base(name) != name && !filepath.IsAbs(name) {
			// The gate resolves it inside each checkout, which doctor does not have.
			rs = append(rs, checkResult{Name: gateToolsCheck, Status: statusOK, Detail: "reviewer " + name + " comes from the workspace"})
			continue
		}
		bin, err := e.lookPath(name)
		if err != nil {
			rs = append(rs, checkResult{
				Name: gateToolsCheck, Status: statusFail,
				Detail: fmt.Sprintf("a review gate needs %q, which is not on PATH, so it can never pass", name),
				Fix:    "install the reviewer on the daemon's machine, or change the gate's `reviewer`",
			})
			continue
		}
		if r, ok := missingFromUnit(name, unitPATH); ok {
			rs = append(rs, r)
			continue
		}
		rs = append(rs, checkResult{Name: gateToolsCheck, Status: statusOK, Detail: "reviewer at " + bin})
	}
	return rs
}

// missingFromUnit warns about a gate tool this shell finds but the installed
// service would not.
func missingFromUnit(name, unitPATH string) (checkResult, bool) {
	if unitPATH == "" || lookPathIn(name, unitPATH) {
		return checkResult{}, false
	}
	return checkResult{
		Name: gateToolsCheck, Status: statusWarn,
		Detail: fmt.Sprintf("gates need %q, which is not on the service unit's PATH (%s)", name, unitPATH),
		Fix:    "add its directory with `lambe service install --force --path DIR`",
	}, true
}

// serviceUnitPATH returns the PATH of the installed unit that runs this
// config. It is empty when no unit is installed, the unit sets no PATH, or it
// runs another config, which the service check reports. It only reads the unit
// file.
func serviceUnitPATH(ctx context.Context, e doctorEnv, configPath string) string {
	mgr, err := e.sys.managerFor("")
	if err != nil {
		return ""
	}
	unitConfig, unitPATH := parseUnit(queryService(ctx, e.sys, mgr, "", false).Unit)
	if unitConfig != "" && filepath.Clean(unitConfig) != filepath.Clean(configPath) {
		return ""
	}
	return unitPATH
}

// runsLocally reports whether runs may use this machine at all.
func runsLocally(cfg *config.Config) bool {
	return cfg.Worker.Local || len(cfg.WorkerHosts()) == 0
}

// ghAuthCommand reports whether gh has a login. `gh auth token` answers from
// local configuration without a network call. It prints the token, so its
// output is discarded and never reaches the report.
func ghAuthCommand(ctx context.Context, bin string) error {
	return exec.CommandContext(ctx, bin, "auth", "token").Run() // #nosec G204 -- fixed gh probe argv
}
