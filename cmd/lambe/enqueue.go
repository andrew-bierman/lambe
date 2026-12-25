package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/enqueue"
)

func runEnqueue(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("lambe enqueue", flag.ContinueOnError)
	cfgPath := flags.String("config", "", configFlagHelp)
	store := storeFlag(flags)
	name := flags.String("workflow", "", "named workflow to run")
	apply := flags.Bool("apply", false, "add the workflow label to the task")
	asJSON := flags.Bool("json", false, "print the preview or result as JSON")
	if err := parseFlags(flags, args); err != nil {
		return err
	}
	if flags.NArg() != 1 || *name == "" {
		return usageError{errors.New("usage: lambe enqueue --workflow NAME [--apply] ISSUE_ID")}
	}
	id := flags.Arg(0)
	if id == "" || strings.HasPrefix(id, "-") {
		return usageError{fmt.Errorf("invalid task ID %q", id)}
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
	_, actor := hostIdentity(cfg)
	local, err := daemon.OpenTracker(cfg.Trackers[0], "", actor)
	if err != nil {
		return err
	}
	ctx := context.Background()
	run, err := planWorkflow(cfg, *name)
	if err != nil {
		return err
	}
	plan, err := enqueue.PrepareRun(ctx, cfg, local, id, *name, run.Gates)
	if err != nil {
		return err
	}
	chosen := plan.Workflow
	if *apply && plan.WouldAdd {
		if err := local.AddWorkflowLabel(ctx, id, chosen.Label); err != nil {
			return err
		}
		if err := enqueue.Confirm(ctx, cfg, local, plan); err != nil {
			return err
		}
	}
	if *asJSON {
		result := enqueueResult{
			SchemaVersion: 1,
			Issue:         id,
			Workflow:      chosen.Name,
			Applied:       *apply,
			WouldAddLabel: plan.WouldAdd,
		}
		return json.NewEncoder(out).Encode(result)
	}
	if _, err := fmt.Fprintf(out, "%s  %s\nWorkflow: %s\nInstructions: %s\nHarness: %s\nGates: %s\n", id, terminalText(plan.Issue.Title), chosen.Name, chosen.Path, run.Settings.Chain()[0], gateSource(run, plan.GateDir)); err != nil {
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
// get, override files included. An unknown name has an empty plan.
func planWorkflow(cfg *config.Config, name string) (daemon.RunPlan, error) {
	one := *cfg
	one.Workflows = nil
	for _, route := range cfg.Workflows {
		if route.Name == name {
			one.Workflows = []config.NamedWorkflow{route}
			break
		}
	}
	if len(one.Workflows) == 0 {
		return daemon.RunPlan{}, nil
	}
	_, plans, err := planRuns(&one)
	if err != nil {
		return daemon.RunPlan{}, fmt.Errorf("%w: %w", enqueue.ErrInvalid, err)
	}
	return plans[0], nil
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

type enqueueResult struct {
	SchemaVersion int    `json:"schema_version"`
	Issue         string `json:"issue"`
	Workflow      string `json:"workflow"`
	Applied       bool   `json:"applied"`
	WouldAddLabel bool   `json:"would_add_label"`
}
