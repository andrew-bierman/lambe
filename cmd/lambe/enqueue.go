package main

import (
	"cmp"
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
	if err := requireLocalTracker(cfg); err != nil {
		return err
	}
	_, actor := hostIdentity(cfg)
	local, err := daemon.OpenTracker(cfg.Trackers[0], "", actor)
	if err != nil {
		return err
	}
	ctx := context.Background()
	plan, err := enqueue.Prepare(ctx, cfg, local, id, *name)
	if err != nil {
		return err
	}
	chosen := plan.Workflow
	if *asJSON {
		result := enqueueResult{
			SchemaVersion: 1,
			Issue:         id,
			Workflow:      chosen.Name,
			Applied:       false,
			WouldAddLabel: plan.WouldAdd,
		}
		if *apply {
			if err := local.AddWorkflowLabel(ctx, id, chosen.Label); err != nil {
				return err
			}
			result.Applied = true
		}
		return json.NewEncoder(out).Encode(result)
	}
	if _, err := fmt.Fprintf(out, "%s  %s\nWorkflow: %s\nInstructions: %s\nHarness: %s\nGates: %s\n", id, terminalText(plan.Issue.Title), chosen.Name, chosen.Path, cmp.Or(chosen.Harness, cfg.Harness), plan.GateDir); err != nil {
		return err
	}
	if !*apply {
		_, err := fmt.Fprintln(out, "Preview only. Add --apply to queue the task.")
		return err
	}
	if err := local.AddWorkflowLabel(ctx, id, chosen.Label); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Queued %s with %s\n", id, chosen.Label)
	return err
}

type enqueueResult struct {
	SchemaVersion int    `json:"schema_version"`
	Issue         string `json:"issue"`
	Workflow      string `json:"workflow"`
	Applied       bool   `json:"applied"`
	WouldAddLabel bool   `json:"would_add_label"`
}
