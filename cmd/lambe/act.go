package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/hostqueue"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/remote"
	"github.com/andrew-bierman/lambe/internal/stateapi"
)

const actUsage = "usage: lambe act add|retry|stop ID [--store NAME] [--workflow NAME] [--reason TEXT] [--apply --idempotency-key KEY]"

// errActFailed marks a refused or failed action that is already reported.
var errActFailed = errors.New("action failed")

type actCall struct {
	req            httpstate.ActionRequest
	key            string
	host, instance string
	configFile     string
	stateDirs      []string
	timeout        time.Duration
	asJSON         bool
}

// runAct previews or applies one operator action, here or on another host.
func runAct(args []string, out io.Writer, dial hostqueue.Dialer) error {
	call, err := parseAct(args)
	if err != nil {
		return err
	}
	var resp httpstate.ActionResponse
	if call.host != "" {
		resp, err = call.onHost(dial)
	} else {
		resp, err = call.local()
	}
	if err != nil {
		var refused *httpstate.ActionError
		if !errors.As(err, &refused) {
			return err
		}
		if !call.asJSON {
			return fmt.Errorf("%s: %s (%s)", terminalText(refused.Code), terminalText(refused.Message), refused.Outcome)
		}
		if err := writeJSONOut(out, refused); err != nil {
			return err
		}
		return errActFailed
	}
	if call.asJSON {
		return writeJSONOut(out, resp)
	}
	return printAction(out, resp)
}

func parseAct(args []string) (actCall, error) {
	var call actCall
	flags := flag.NewFlagSet("lambe act", flag.ContinueOnError)
	flags.StringVar(&call.req.Workflow, "workflow", "", "workflow to run")
	flags.StringVar(&call.req.Reason, "reason", "", "why the task is stopped")
	flags.StringVar(&call.host, "host", "", "configured host to act on")
	flags.StringVar(&call.instance, "instance", "", "daemon instance")
	flags.StringVar(&call.req.Store, "store", "", storeFlagHelp)
	flags.Func("state-dir", "state directory (repeatable)", func(dir string) error {
		if dir == "" {
			return errors.New("state directory must not be empty")
		}
		call.stateDirs = append(call.stateDirs, dir)
		return nil
	})
	apply := flags.Bool("apply", false, "perform the action")
	flags.StringVar(&call.key, "idempotency-key", "", "key for a replay-safe apply")
	flags.StringVar(&call.req.ExpectState, "expect-state", "", "required current state")
	flags.StringVar(&call.req.Via, "via", "", "label for the audit line")
	// A large GitHub Project takes tens of seconds to read, and an action
	// also waits for the running tick.
	flags.DurationVar(&call.timeout, "timeout", 2*time.Minute, "longest wait")
	flags.StringVar(&call.configFile, "config", "", configFlagHelp)
	flags.BoolVar(&call.asJSON, "json", false, "print JSON")
	// Flags may come before or after the verb and the ID.
	var words []string
	for {
		if err := parseFlags(flags, args); err != nil {
			return call, err
		}
		if flags.NArg() == 0 {
			break
		}
		words = append(words, flags.Arg(0))
		args = flags.Args()[1:]
	}
	if len(words) != 2 {
		return call, usageError{errors.New(actUsage)}
	}
	dryRun := !*apply
	call.req.Schema, call.req.Action, call.req.Issue, call.req.DryRun = httpstate.ActionSchema, words[0], words[1], &dryRun
	switch {
	case call.key != "" && !*apply:
		return call, usageError{errors.New("--idempotency-key requires --apply")}
	case call.req.Store != "" && call.instance != "":
		return call, usageError{errors.New("use --store or --instance, not both")}
	case call.timeout <= 0:
		return call, usageError{fmt.Errorf("--timeout must be positive, got %s", call.timeout)}
	// A remote shell would expand these.
	case strings.HasPrefix(call.req.Issue, "~") || strings.HasPrefix(call.key, "~"):
		return call, usageError{errors.New("an ID or key cannot begin with ~")}
	}
	if err := call.req.Validate(call.key); err != nil {
		return call, usageError{err}
	}
	return call, nil
}

// failed is a refusal of the CLI itself. unknown marks a write that may have
// landed, which only an apply can be.
func (c actCall) failed(code string, unknown bool, format string, args ...any) *httpstate.ActionError {
	e := httpstate.NewActionError(code, fmt.Sprintf(format, args...))
	if unknown && c.req.Apply() {
		e.Outcome = httpstate.OutcomeUnknown
	}
	return e
}

func (c actCall) local() (httpstate.ActionResponse, error) {
	var empty httpstate.ActionResponse
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	dirs := c.stateDirs
	if len(dirs) == 0 {
		dirs = []string{daemon.DefaultStateDir()}
	}
	configPath := c.configFile
	if configPath != "" {
		abs, err := filepath.Abs(configPath)
		if err != nil {
			return empty, err
		}
		configPath = abs
	}
	var live []stateapi.Endpoint
	for _, dir := range dirs {
		found, err := stateapi.Endpoints(ctx, dir)
		if err != nil {
			return empty, c.failed(httpstate.CodeDaemonUnavailable, false, "%v", err)
		}
		for _, ep := range found {
			if (c.instance == "" || ep.Instance == c.instance) && (configPath == "" || ep.ConfigPath == configPath) {
				live = append(live, ep)
			}
		}
	}
	live = oneEndpointPerDaemon(live, c.req.Store)
	switch {
	case len(live) == 0:
		return empty, c.failed(httpstate.CodeDaemonUnavailable, false, "no live daemon with the state API under %s; start one with stateapi.enable", strings.Join(dirs, ", "))
	case len(live) > 1:
		names := make([]string, len(live))
		for i, ep := range live {
			names[i] = ep.Instance
		}
		return empty, c.failed(httpstate.CodeBadRequest, false, "several daemons are live; choose one with --instance or --config: %s", strings.Join(names, ", "))
	}
	// --instance already names the store: its token does.
	if live[0].Store != "" && c.req.Store == "" && c.instance == "" {
		c.req.Store = httpstate.AnyStore
	}
	client, err := stateapi.NewClient(live[0], stateapi.WithTimeout(c.timeout))
	if err != nil {
		return empty, c.failed(httpstate.CodeDaemonUnavailable, false, "%v", err)
	}
	resp, err := client.Act(ctx, c.req, c.key)
	var refused *httpstate.ActionError
	var status *stateapi.StatusError
	switch {
	case err == nil:
		return resp, nil
	case errors.As(err, &refused):
		return empty, refused
	case errors.As(err, &status) && status.Code < http.StatusInternalServerError:
		// No action error: an older daemon, or the request never reached it.
		// A server error says neither, so it falls through as unknown.
		return empty, c.failed(httpstate.CodeIncompatible, false, "the daemon refused the request (status %d); upgrade or restart it", status.Code)
	case errors.Is(err, syscall.ECONNREFUSED):
		return empty, c.failed(httpstate.CodeDaemonUnavailable, false, "the daemon is not answering")
	case errors.Is(err, context.DeadlineExceeded):
		return empty, c.failed(httpstate.CodeUnknownOutcome, true, "no answer within %s", c.timeout)
	default:
		return empty, c.failed(httpstate.CodeUnknownOutcome, true, "%v", err)
	}
}

// oneEndpointPerDaemon keeps one endpoint of each multiplexed daemon, whose
// stores share an address. If some daemons say they have the named store, only
// those count; a store that is down has no endpoint to say so.
func oneEndpointPerDaemon(live []stateapi.Endpoint, store string) []stateapi.Endpoint {
	hasStore := func(ep stateapi.Endpoint) bool { return ep.Store == store }
	if store != "" && slices.ContainsFunc(live, hasStore) {
		live = slices.DeleteFunc(live, func(ep stateapi.Endpoint) bool { return !hasStore(ep) })
	}
	var out []stateapi.Endpoint
	for _, ep := range live {
		if ep.Store == "" || !slices.ContainsFunc(out, func(o stateapi.Endpoint) bool { return o.Addr == ep.Addr }) {
			out = append(out, ep)
		}
	}
	return out
}

// remoteArgs is the act command run on host. It never passes --host, so a
// host cannot chain to another. Free text travels as --flag=value, which the
// remote shell never expands.
func (c actCall) remoteArgs(host config.Host) []string {
	args := []string{host.Lambe, "act", c.req.Action, c.req.Issue, "--json"}
	dirs := c.stateDirs
	if len(dirs) == 0 {
		dirs = host.StateDirs
	}
	for _, dir := range dirs {
		args = append(args, "--state-dir", dir)
	}
	for _, f := range [][2]string{
		{"--workflow", c.req.Workflow},
		{"--reason", c.req.Reason},
		{"--instance", c.instance},
		{"--store", c.req.Store},
		{"--expect-state", c.req.ExpectState},
		{"--via", c.req.Via},
	} {
		if f[1] != "" {
			args = append(args, f[0]+"="+f[1])
		}
	}
	if c.req.Apply() {
		args = append(args, "--apply", "--idempotency-key="+c.key)
	}
	return append(args, "--timeout="+c.timeout.String())
}

func (c actCall) onHost(dial hostqueue.Dialer) (httpstate.ActionResponse, error) {
	var empty httpstate.ActionResponse
	hosts, err := selectHosts(c.configFile, false, []string{c.host})
	if err != nil {
		return empty, err
	}
	host := hosts[0]
	transport, err := dial(host, c.timeout/2)
	if err != nil {
		return empty, c.failed(httpstate.CodeHostOffline, false, "cannot reach host %s: %v", host.Name, err)
	}
	ctx, stop := signalStopContext(context.Background())
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	res, err := remote.RunLogin(ctx, transport, c.remoteArgs(host))
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return empty, c.failed(httpstate.CodeHostTimeout, true, "host %s did not answer within %s", host.Name, c.timeout)
	case errors.Is(err, exec.ErrNotFound):
		return empty, c.failed(httpstate.CodeHostOffline, false, "the %s client is not installed on this machine", host.Transport)
	case errors.Is(err, remote.ErrOutputTooLarge):
		return empty, c.failed(httpstate.CodeIncompatible, true, "host %s returned too much output", host.Name)
	case err != nil:
		return empty, c.failed(httpstate.CodeHostOffline, true, "host %s: %v", host.Name, err)
	case res.ExitCode == 126 || res.ExitCode == 127:
		return empty, c.failed(httpstate.CodeLambeMissing, false, "cannot run %q on host %s; install lambe there or set the host's lambe key", host.Lambe, host.Name)
	case !res.Started:
		return empty, c.failed(httpstate.CodeIncompatible, false, "the login shell of host %s failed before lambe started (exit %d); check its profile", host.Name, res.ExitCode)
	case res.ExitCode == exitUsage:
		return empty, c.failed(httpstate.CodeIncompatible, false, "the lambe on host %s does not take this action; upgrade it", host.Name)
	}
	return c.decodeHost(host.Name, res)
}

// decodeHost reads the untrusted answer of a host's lambe.
func (c actCall) decodeHost(host string, res remote.LoginResult) (httpstate.ActionResponse, error) {
	var empty httpstate.ActionResponse
	var got struct {
		httpstate.ActionResponse
		Error     string   `json:"error"`
		Message   string   `json:"message"`
		Outcome   string   `json:"outcome"`
		Workflows []string `json:"workflows"`
	}
	bad := c.failed(httpstate.CodeIncompatible, true, "unreadable answer from the lambe on host %s (exit %d)", host, res.ExitCode)
	if err := json.NewDecoder(bytes.NewReader(res.Stdout)).Decode(&got); err != nil || got.Schema != httpstate.ActionSchema {
		return empty, bad
	}
	if res.ExitCode != 0 {
		if got.Error == "" || (got.Outcome != httpstate.OutcomeNotApplied && got.Outcome != httpstate.OutcomeUnknown) {
			return empty, bad
		}
		refused := httpstate.NewActionError(got.Error, got.Message)
		refused.Outcome, refused.Workflows = got.Outcome, got.Workflows
		return empty, refused
	}
	if got.Action != c.req.Action || got.Issue != c.req.Issue || got.DryRun == c.req.Apply() || got.Applied != c.req.Apply() {
		return empty, bad
	}
	return got.ActionResponse, nil
}

func printAction(out io.Writer, resp httpstate.ActionResponse) error {
	effects := slices.Clone(resp.Effects)
	for i := range effects {
		effects[i] = terminalText(effects[i])
	}
	state := "Preview only. Add --apply --idempotency-key KEY to perform it."
	switch {
	case resp.Replayed:
		state = "Already applied (receipt " + terminalText(resp.ReceiptID) + ")."
	case resp.Applied:
		state = "Applied (receipt " + terminalText(resp.ReceiptID) + ")."
	}
	where := "on " + terminalText(resp.Machine)
	if resp.Store != "" {
		where = "in " + terminalText(resp.Store) + " " + where
	}
	_, err := fmt.Fprintf(out, "%s %s %s: %s -> %s\n  %s\n%s\n",
		terminalText(resp.Action), terminalText(resp.Issue), where,
		terminalText(resp.StateBefore), terminalText(resp.StateAfter), strings.Join(effects, "\n  "), state)
	return err
}
