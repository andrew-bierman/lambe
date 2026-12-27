package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/enqueue"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/logging"
	"github.com/andrew-bierman/lambe/internal/ops"
)

func runEnqueue(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("lambe enqueue", flag.ContinueOnError)
	cfgPath := flags.String("config", "", configFlagHelp)
	store := storeFlag(flags)
	name := flags.String("workflow", "", "named workflow to run")
	apply := flags.Bool("apply", false, "add the workflow label to the task")
	idempotencyKey := flags.String("idempotency-key", "", "idempotency key for replay-safe daemon enqueue via the state API")
	asJSON := flags.Bool("json", false, "print the preview or result as JSON")
	if err := parseFlags(flags, args); err != nil {
		return err
	}
	if flags.NArg() != 1 || *name == "" {
		return usageError{errors.New("usage: lambe enqueue --workflow NAME [--apply] [--idempotency-key KEY] ISSUE_ID")}
	}
	id := flags.Arg(0)
	if id == "" || strings.HasPrefix(id, "-") {
		return usageError{fmt.Errorf("invalid task ID %q", id)}
	}
	if *idempotencyKey != "" && !*apply {
		return usageError{errors.New("--idempotency-key requires --apply")}
	}
	path, err := cliConfigPath(*cfgPath)
	if err != nil {
		return err
	}
	if err := requireConfig(path); err != nil {
		return err
	}
	cfg, err := config.Load(config.Options{File: path})
	if err != nil {
		return err
	}
	if cfg, err = requireStore(cfg, *store); err != nil {
		return err
	}
	if err := requireLocalTracker(cfg); err != nil {
		return err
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
	defer svc.Close()

	ctx := context.Background()
	dryRun := !*apply
	req := httpstate.EnqueueRequest{
		Issue:    id,
		Workflow: *name,
		DryRun:   &dryRun,
	}
	var outcome ops.EnqueueOutcome
	if *idempotencyKey != "" || *asJSON {
		outcome, err = svc.EnqueueDetailed(ctx, req, *idempotencyKey, *idempotencyKey != "")
	} else {
		outcome, err = svc.EnqueueLocal(ctx, id, *name, *apply)
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSONOut(out, outcome.Response)
	}
	if outcome.ViaDaemon {
		if !outcome.Response.Applied {
			_, err := fmt.Fprintf(out, "%s  workflow %s (would_add_label=%t)\nPreview only. Add --apply to queue the task.\n",
				terminalText(outcome.Response.Issue), terminalText(outcome.Response.Workflow), outcome.Response.WouldAddLabel)
			return err
		}
		_, err := fmt.Fprintf(out, "Queued %s on %s (receipt %s)\n",
			terminalText(outcome.Response.Issue), terminalText(outcome.Response.Workflow), outcome.Response.ReceiptID)
		return err
	}
	chosen := outcome.Plan.Workflow
	if _, err := fmt.Fprintf(out, "%s  %s\nWorkflow: %s\nInstructions: %s\nHarness: %s\nGates: %s\n", id, terminalText(outcome.Plan.Issue.Title), chosen.Name, chosen.Path, outcome.Run.Settings.Chain()[0], gateSource(outcome.Run, outcome.Plan.GateDir)); err != nil {
		return err
	}
	if !*apply {
		_, err := fmt.Fprintln(out, "Preview only. Add --apply to queue the task.")
		return err
	}
	_, err = fmt.Fprintf(out, "Queued %s with %s\n", id, chosen.Label)
	return err
}

// planWorkflow resolves the settings and gates a run on the named workflow would
// get from the override files on disk.
func planWorkflow(cfg *config.Config, name string) (daemon.RunPlan, error) {
	set, err := daemon.LoadOverrides(cfg)
	if err != nil {
		return daemon.RunPlan{}, fmt.Errorf("%w: %w", enqueue.ErrInvalid, err)
	}
	return daemon.PlanWorkflow(cfg, set.Layers(), name)
}

// gateSource says where a run's completion gates come from; dir is the
// configured directory.
func gateSource(run daemon.RunPlan, dir string) string {
	switch source := run.Sources["gates"]; {
	case run.Settings.GateChecks != nil:
		return fmt.Sprintf("%d check(s) from %s", len(run.Gates), source)
	case run.Settings.GateDir != nil:
		return fmt.Sprintf("%s (from %s)", *run.Settings.GateDir, source)
	}
	return dir
}
