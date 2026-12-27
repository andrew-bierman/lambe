package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/logging"
	"github.com/andrew-bierman/lambe/internal/mcp"
	"github.com/andrew-bierman/lambe/internal/ops"
)

func openOps(configFile, store string, requireTracker bool) (*ops.Service, error) {
	cfg, path, err := loadConfig(configFile)
	if err != nil {
		return nil, err
	}
	if cfg, err = requireStore(cfg, store); err != nil {
		return nil, err
	}
	if requireTracker {
		if err := requireLocalTracker(cfg); err != nil {
			return nil, err
		}
	}
	machine, actor := hostIdentity(cfg)
	stateDir, source := daemon.ResolveStateDir()
	svc := ops.New(ops.Options{
		Config:         cfg,
		ConfigPath:     path,
		StateDir:       stateDir,
		StateDirSource: source,
		Machine:        machine,
		Actor:          actor,
		Version:        buildVersion().Version,
		Log:            logging.Default(),
	})
	return svc, nil
}

func writeJSONOut(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func runQueue(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("lambe queue", flag.ContinueOnError)
	configFile := fs.String("config", "", configFlagHelp)
	store := storeFlag(fs)
	asJSON := fs.Bool("json", false, "print the queue as JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	svc, err := openOps(*configFile, *store, true)
	if err != nil {
		return err
	}
	defer svc.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	resp, err := svc.Queue(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSONOut(out, resp)
	}
	if len(resp.Rows) == 0 {
		_, err := fmt.Fprintln(out, "queue is empty")
		return err
	}
	tw := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tSTATE\tREASON\tTITLE")
	for _, row := range resp.Rows {
		state := "ready"
		if row.Blocked {
			state = "blocked"
		}
		reason := row.Reason
		if len(row.Blockers) > 0 {
			ids := make([]string, 0, len(row.Blockers))
			for _, b := range row.Blockers {
				ids = append(ids, b.ID)
			}
			if reason == "" {
				reason = "blocked by " + strings.Join(ids, ", ")
			}
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", terminalText(row.ID), state, terminalText(reason), terminalText(row.Title))
	}
	return tw.Flush()
}

func runHistory(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("lambe history", flag.ContinueOnError)
	configFile := fs.String("config", "", configFlagHelp)
	store := storeFlag(fs)
	asJSON := fs.Bool("json", false, "print run history as JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	svc, err := openOps(*configFile, *store, false)
	if err != nil {
		return err
	}
	defer svc.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	resp, err := svc.History(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSONOut(out, resp)
	}
	if len(resp.Runs) == 0 {
		_, err := fmt.Fprintln(out, "no run history")
		return err
	}
	tw := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ISSUE\tATTEMPTS\tSTATUS\tUPDATED\tTITLE")
	for _, r := range resp.Runs {
		status := cmp.Or(r.Phase, r.State, "-")
		_, _ = fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\n",
			terminalText(r.Issue), max(1, r.AttemptCount), terminalText(status), cmp.Or(r.UpdatedAt, "-"), terminalText(r.Title))
	}
	return tw.Flush()
}

func runIssue(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("lambe issue", flag.ContinueOnError)
	configFile := fs.String("config", "", configFlagHelp)
	store := storeFlag(fs)
	asJSON := fs.Bool("json", false, "print issue detail as JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 || strings.TrimSpace(fs.Arg(0)) == "" {
		return usageError{errors.New("usage: lambe issue [--config FILE] [--store NAME] [--json] ISSUE_ID")}
	}
	svc, err := openOps(*configFile, *store, false)
	if err != nil {
		return err
	}
	defer svc.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	resp, err := svc.Issue(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSONOut(out, resp)
	}
	say(out, "issue:      %s\nstate:      %s\n", terminalText(resp.Issue), terminalText(resp.State))
	if resp.Phase != "" {
		say(out, "phase:      %s\n", terminalText(resp.Phase))
	}
	if resp.Attempt > 0 {
		say(out, "attempt:    %d\n", resp.Attempt)
	}
	if resp.Turn > 0 {
		say(out, "turn:       %d\n", resp.Turn)
	}
	if resp.Workflow != "" {
		say(out, "workflow:   %s\n", terminalText(resp.Workflow))
	}
	if resp.Session != "" {
		say(out, "session:    %s\n", terminalText(resp.Session))
	}
	if resp.Workspace != "" {
		say(out, "workspace:  %s\n", terminalText(resp.Workspace))
	}
	say(out, "last_event: %s\n", cmp.Or(resp.LastEventAge, "n/a"))
	if resp.Stalled {
		say(out, "stalled:    true\n")
	}
	if resp.WakeAt != "" {
		say(out, "wake_at:    %s\n", resp.WakeAt)
	}
	if resp.LastGate != "" {
		say(out, "last_gate:  %s\n", terminalText(resp.LastGate))
	}
	if resp.Summary != "" {
		say(out, "summary:    %s\n", terminalText(resp.Summary))
	}
	if resp.Tail != "" {
		say(out, "\n%s\n", terminalText(resp.Tail))
	}
	return nil
}

func runRefresh(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("lambe refresh", flag.ContinueOnError)
	configFile := fs.String("config", "", configFlagHelp)
	store := storeFlag(fs)
	asJSON := fs.Bool("json", false, "print the refresh result as JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	svc, err := openOps(*configFile, *store, false)
	if err != nil {
		return err
	}
	defer svc.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	resp, err := svc.Refresh(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSONOut(out, resp)
	}
	if resp.Queued {
		say(out, "refresh queued (pid %d)\n", resp.Daemon.PID)
	} else {
		say(out, "refresh coalesced into active cycle (pid %d)\n", resp.Daemon.PID)
	}
	return nil
}

const runsUsage = "usage: lambe runs list|status|output|spawn|cancel [flags]"

type cliRunStatus struct {
	Handle              string `json:"handle"`
	IssueID             string `json:"issue_id,omitempty"`
	State               string `json:"state"`
	Attempt             int    `json:"attempt"`
	LastEventAgeSeconds int64  `json:"last_event_age_seconds,omitempty"`
	WakeAt              string `json:"wake_at,omitempty"`
	Outcome             string `json:"outcome,omitempty"`
}

type cliRunList struct {
	Runs []cliRunStatus `json:"runs"`
}

type cliRunOutput struct {
	Handle    string         `json:"handle"`
	Artifacts []mcp.Artifact `json:"artifacts"`
	Tail      string         `json:"tail,omitempty"`
	Truncated bool           `json:"truncated"`
}

type cliRunSpawn struct {
	Handle  string `json:"handle"`
	IssueID string `json:"issue_id"`
	Status  string `json:"status"`
}

type cliRunCancel struct {
	Handle  string `json:"handle"`
	State   string `json:"state"`
	Outcome string `json:"outcome,omitempty"`
}

func runRuns(args []string, out io.Writer) error {
	if len(args) == 0 {
		return usageError{errors.New(runsUsage)}
	}
	sub := args[0]
	switch sub {
	case "list", "status", "output", "spawn", "cancel":
	default:
		return usageError{errors.New(runsUsage)}
	}
	fs := flag.NewFlagSet("lambe runs "+sub, flag.ContinueOnError)
	configFile := fs.String("config", "", configFlagHelp)
	store := storeFlag(fs)
	asJSON := fs.Bool("json", false, "print JSON")
	var prompt, workspace *string
	if sub == "spawn" {
		prompt = fs.String("prompt", "", "initial prompt for the spawned agent")
		workspace = fs.String("workspace", "", "working directory for the run")
	}
	if err := parseFlags(fs, args[1:]); err != nil {
		return err
	}
	if (sub == "list" && fs.NArg() != 0) || (sub != "list" && fs.NArg() != 1) {
		return usageError{errors.New(runsUsage)}
	}
	svc, err := openOps(*configFile, *store, sub == "spawn")
	if err != nil {
		return err
	}
	defer svc.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	switch sub {
	case "list":
		runs, err := svc.ListRuns(ctx)
		if err != nil {
			return err
		}
		res := cliRunList{Runs: make([]cliRunStatus, 0, len(runs))}
		for _, r := range runs {
			res.Runs = append(res.Runs, toCLIRunStatus(r.Handle, r.IssueID, r.Status))
		}
		if *asJSON {
			return writeJSONOut(out, res)
		}
		if len(res.Runs) == 0 {
			_, err := fmt.Fprintln(out, "no supervised runs")
			return err
		}
		tw := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "HANDLE\tISSUE\tSTATE\tATTEMPT\tOUTCOME")
		for _, r := range res.Runs {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n",
				terminalText(r.Handle), terminalText(cmp.Or(r.IssueID, r.Handle)), r.State, r.Attempt, terminalText(cmp.Or(r.Outcome, "-")))
		}
		return tw.Flush()

	case "status":
		h, err := mcp.ParseRunHandle(fs.Arg(0))
		if err != nil {
			return usageError{err}
		}
		st, err := svc.RunStatus(ctx, h)
		if err != nil {
			return err
		}
		res := toCLIRunStatus(h, st.IssueID, st)
		if *asJSON {
			return writeJSONOut(out, res)
		}
		say(out, "handle:  %s\nstate:   %s\nattempt: %d\n", terminalText(res.Handle), res.State, res.Attempt)
		if res.IssueID != "" {
			say(out, "issue:   %s\n", terminalText(res.IssueID))
		}
		if res.WakeAt != "" {
			say(out, "wake_at: %s\n", res.WakeAt)
		}
		if res.Outcome != "" {
			say(out, "outcome: %s\n", terminalText(res.Outcome))
		}
		return nil

	case "output":
		h, err := mcp.ParseRunHandle(fs.Arg(0))
		if err != nil {
			return usageError{err}
		}
		ro, err := svc.RunOutput(ctx, h)
		if err != nil {
			return err
		}
		artifacts := ro.Artifacts
		if artifacts == nil {
			artifacts = []mcp.Artifact{}
		}
		res := cliRunOutput{Handle: h.String(), Artifacts: artifacts, Tail: ro.Tail, Truncated: ro.Truncated}
		if *asJSON {
			return writeJSONOut(out, res)
		}
		for _, a := range res.Artifacts {
			say(out, "artifact: %s (%s, %d bytes)\n", terminalText(a.Path), terminalText(a.Kind), a.Bytes)
		}
		if res.Tail != "" {
			say(out, "%s\n", terminalText(res.Tail))
		} else if len(res.Artifacts) == 0 {
			say(out, "no output for %s\n", terminalText(res.Handle))
		}
		return nil

	case "spawn":
		issueID := fs.Arg(0)
		if _, err := mcp.ParseRunHandle(issueID); err != nil {
			return usageError{err}
		}
		h, err := svc.SpawnRun(ctx, mcp.RunSpec{
			IssueID:   issueID,
			Prompt:    *prompt,
			Workspace: *workspace,
		})
		if err != nil {
			return err
		}
		st, stErr := svc.RunStatus(ctx, h)
		status := mcp.StatePending.String()
		resolvedIssue := issueID
		if stErr == nil {
			status = cmp.Or(st.State.String(), status)
			resolvedIssue = cmp.Or(st.IssueID, issueID)
		}
		res := cliRunSpawn{Handle: h.String(), IssueID: resolvedIssue, Status: status}
		if *asJSON {
			return writeJSONOut(out, res)
		}
		say(out, "spawned %s (issue %s, status %s)\n", terminalText(res.Handle), terminalText(res.IssueID), res.Status)
		return nil

	case "cancel":
		h, err := mcp.ParseRunHandle(fs.Arg(0))
		if err != nil {
			return usageError{err}
		}
		cr, err := svc.CancelRun(ctx, h)
		if err != nil {
			return err
		}
		res := cliRunCancel{Handle: h.String(), State: cr.State.String(), Outcome: cr.Outcome}
		if *asJSON {
			return writeJSONOut(out, res)
		}
		say(out, "canceled %s (%s)\n", terminalText(res.Handle), res.State)
		return nil
	}
	return usageError{errors.New(runsUsage)}
}

func toCLIRunStatus(h mcp.RunHandle, issueID string, st mcp.RunStatus) cliRunStatus {
	out := cliRunStatus{
		Handle:  h.String(),
		IssueID: cmp.Or(issueID, st.IssueID),
		State:   st.State.String(),
		Attempt: st.Attempt,
		Outcome: st.Outcome,
	}
	if !st.LastEventAt.IsZero() {
		out.LastEventAgeSeconds = max(0, int64(time.Since(st.LastEventAt).Round(time.Second)/time.Second))
	}
	if !st.WakeAt.IsZero() {
		out.WakeAt = st.WakeAt.UTC().Format(time.RFC3339)
	}
	return out
}

func printSnapshotText(out io.Writer, snap httpstate.SnapshotResponse) error {
	say(out, "daemon: pid %d  machine %s  actor %s", snap.Daemon.PID, cmp.Or(snap.Daemon.Machine, "-"), cmp.Or(snap.Daemon.Actor, "-"))
	if snap.TickAt != "" {
		say(out, "  tick %s", snap.TickAt)
	}
	say(out, "\n\nactive runs:\n")
	if len(snap.Runs) == 0 {
		say(out, "  (none)\n")
	} else {
		tw := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  ISSUE\tSTATE\tPHASE\tATTEMPT\tLAST EVENT\tSTALLED")
		for _, r := range snap.Runs {
			_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\t%d\t%s\t%t\n",
				terminalText(r.Issue), terminalText(r.State), terminalText(cmp.Or(r.Phase, "-")), r.Attempt, terminalText(r.LastEventAge), r.Stalled)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	say(out, "needs human:\n")
	if len(snap.NeedsHuman) == 0 {
		say(out, "  (none)\n")
	} else {
		tw := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  ISSUE\tREASON\tDETAIL")
		for _, nh := range snap.NeedsHuman {
			_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\n", terminalText(nh.Issue), terminalText(nh.Reason), terminalText(cmp.Or(nh.Detail, "-")))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	say(out, "gate rejections:\n")
	if len(snap.GateRejections) == 0 {
		say(out, "  (none)\n")
	} else {
		tw := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  ISSUE\tAT\tREASON")
		for _, gr := range snap.GateRejections {
			_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\n", terminalText(gr.Issue), cmp.Or(gr.At, "-"), terminalText(gr.Reason))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	return nil
}
