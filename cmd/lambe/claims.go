package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"text/tabwriter"
	"time"

	"github.com/andrew-bierman/lambe/internal/httpstate"
)

const claimsUsage = "usage: lambe claims list [--config FILE] [--store NAME] [--json] | lambe claims release [--config FILE] [--store NAME] [--force] [--json] ISSUE"

// runClaims implements `lambe claims list|release`: the operator's view of
// orphaned claims and the only path that ever releases one.
func runClaims(args []string, out io.Writer) error {
	if len(args) == 0 || (args[0] != "list" && args[0] != "release") {
		return usageError{errors.New(claimsUsage)}
	}
	sub := args[0]
	fs := flag.NewFlagSet("lambe claims "+sub, flag.ContinueOnError)
	configFile := fs.String("config", "", configFlagHelp)
	store := storeFlag(fs)
	force := fs.Bool("force", false, "release without checking workspace and agent (release only)")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := parseFlags(fs, args[1:]); err != nil {
		return err
	}
	if (sub == "list" && fs.NArg() != 0) || (sub == "release" && fs.NArg() != 1) || (sub == "list" && *force) {
		return usageError{errors.New(claimsUsage)}
	}
	svc, err := openOps(*configFile, *store, true)
	if err != nil {
		return err
	}
	defer svc.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if sub == "release" {
		resp, err := svc.ReleaseClaim(ctx, httpstate.ClaimReleaseRequest{
			Issue: fs.Arg(0),
			Force: *force,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return writeJSONOut(out, resp)
		}
		_, err = fmt.Fprintf(out, "released %s\n", resp.Issue)
		return err
	}
	resp, err := svc.Claims(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSONOut(out, resp)
	}
	if len(resp.Claims) == 0 {
		_, err := fmt.Fprintln(out, "no orphaned claims")
		return err
	}
	tw := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ISSUE\tAGE\tOWNER\tWORKSPACE\tREASON")
	for _, c := range resp.Claims {
		ws := "absent"
		if c.WorkspacePresent {
			ws = "present"
		}
		age := (time.Duration(c.AgeSeconds) * time.Second).Truncate(time.Minute)
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", c.Issue, age, c.Owner, ws, c.Reason)
	}
	return tw.Flush()
}
