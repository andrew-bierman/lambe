package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/hostqueue"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/stateapi"
)

// globalQueue and globalRun are the elements of `lambe global --json`, shared
// with the reader of other hosts' output.
type (
	globalQueue = hostqueue.Queue
	globalRun   = hostqueue.Run
)

func runGlobal(args []string, out io.Writer) error {
	return runGlobalWith(args, out, hostqueue.Dial)
}

// runGlobalWith is runGlobal with the way to reach other hosts injected.
func runGlobalWith(args []string, out io.Writer, dial hostqueue.Dialer) error {
	fs := flag.NewFlagSet("lambe global", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print all discovered queues as JSON")
	onlyProject := fs.Bool("project", false, "only queues of the project that holds the current directory")
	allHosts := fs.Bool("all-hosts", false, "also query every configured host")
	timeout := fs.Duration("timeout", hostqueue.DefaultTimeout, "longest wait for each host")
	configFile := fs.String("config", "", configFlagHelp)
	var hostNames []string
	fs.Func("host", "also query this configured host (repeatable)", func(name string) error {
		if name == "" {
			return errors.New("host name must not be empty")
		}
		hostNames = append(hostNames, name)
		return nil
	})
	var dirs []string
	fs.Func("state-dir", "directory to discover (repeatable; defaults to the current Lambe state dir)", func(path string) error {
		if path == "" {
			return errors.New("state directory must not be empty")
		}
		dirs = append(dirs, path)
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
	if len(dirs) == 0 {
		dirs = append(dirs, daemon.DefaultStateDir())
	}
	// Only a call that names hosts reads the config, so a broken one cannot
	// stop a local listing.
	var hosts []config.Host
	if *allHosts || len(hostNames) > 0 {
		if *onlyProject {
			return usageError{errors.New("--project selects a folder on this machine; it cannot be combined with --host or --all-hosts")}
		}
		var err error
		if hosts, err = selectHosts(*configFile, *allHosts, hostNames); err != nil {
			return err
		}
	}
	queues, err := collectQueues(dirs, hosts, hostqueue.Client{Timeout: *timeout, Dial: dial})
	if err != nil {
		return err
	}
	if *onlyProject {
		if queues, err = queuesOfCurrentProject(queues); err != nil {
			return err
		}
	}
	if *asJSON {
		return json.NewEncoder(out).Encode(queues)
	}
	if len(queues) == 0 {
		_, err := fmt.Fprintln(out, "No live Lambe instances found. Start a daemon or check the state directories.")
		return err
	}
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	say(table, "HOST\tINSTANCE\tSTATE DIRECTORY\tTASK\tSTATE\tTITLE\n")
	for _, queue := range queues {
		machine, instance, source := globalCell(queue.Machine), globalCell(queue.Instance), globalCell(queue.StateDir)
		if queue.Host != "" {
			machine = globalCell(queue.Host)
		}
		if queue.ErrorKind != "" { // the whole host, not one of its instances
			instance, source = "—", "—"
		}
		if queue.Error != "" {
			say(table, "%s\t%s\t%s\t—\tunavailable\t%s\n", machine, instance, source, globalCell(queue.Error))
		} else if len(queue.Rows) == 0 && len(queue.Runs) == 0 {
			say(table, "%s\t%s\t%s\t—\tempty\t\n", machine, instance, source)
		}
		active := make(map[string]bool, len(queue.Runs))
		for _, run := range queue.Runs {
			active[run.ID] = true
			say(table, "%s\t%s\t%s\t%s\t%s\t%s\n", machine, instance, source, globalCell(run.ID), globalCell(run.Phase), globalCell(run.Title))
		}
		for _, row := range queue.Rows {
			id := globalCell(row.ID)
			if active[row.ID] {
				continue // readiness can lag behind a newly claimed run
			}
			status := "ready"
			if row.Blocked {
				status = "blocked"
			}
			say(table, "%s\t%s\t%s\t%s\t%s\t%s\n", machine, instance, source, id, status, globalCell(row.Title))
		}
	}
	return table.Flush()
}

// selectHosts returns the configured hosts a call asked for, in config order.
func selectHosts(configFile string, all bool, names []string) ([]config.Host, error) {
	cfg, path, err := loadConfig(configFile)
	if err != nil {
		return nil, err
	}
	if len(cfg.Hosts) == 0 {
		where := "no config file was found"
		if path != "" {
			where = path + " has no hosts list"
		}
		return nil, usageError{fmt.Errorf("no hosts are configured: %s", where)}
	}
	known := make([]string, 0, len(cfg.Hosts))
	var picked []config.Host
	for _, host := range cfg.Hosts {
		known = append(known, host.Name)
		if all || slices.Contains(names, host.Name) {
			picked = append(picked, host)
		}
	}
	for _, name := range names {
		if !slices.Contains(known, name) {
			return nil, usageError{fmt.Errorf("unknown host %q; configured hosts: %s", name, strings.Join(known, ", "))}
		}
	}
	return picked, nil
}

// collectQueues reads this machine's queues and those of hosts at the same
// time. Local queues come first, then each host's in the given order.
func collectQueues(dirs []string, hosts []config.Host, client hostqueue.Client) ([]globalQueue, error) {
	ctx := context.Background()
	remotes := make(chan []globalQueue, 1)
	if len(hosts) > 0 {
		// Transport clients run in their own process groups, so an interrupt
		// at the terminal has to be passed on to them.
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		go func() { remotes <- client.Query(ctx, hosts) }()
	} else {
		remotes <- nil
	}
	localCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	queues, err := discoverQueues(localCtx, dirs)
	if err != nil {
		return nil, err
	}
	for _, queue := range <-remotes {
		queues = append(queues, cleanRemoteQueue(queue))
	}
	if ctx.Err() != nil {
		return nil, errors.New("interrupted")
	}
	return queues, nil
}

// cleanRemoteQueue strips terminal control characters from another host's
// text, which a script may print straight from the JSON. Task IDs stay exact
// because they are opaque keys; the table cleans them when it prints them.
func cleanRemoteQueue(queue globalQueue) globalQueue {
	for _, text := range []*string{
		&queue.StateDir, &queue.Instance, &queue.Machine, &queue.ConfigPath, &queue.ProjectDir, &queue.Error,
	} {
		*text = terminalText(*text)
	}
	for i := range queue.Runs {
		run := &queue.Runs[i]
		run.Title, run.Phase, run.Workflow = globalCell(run.Title), globalCell(run.Phase), globalCell(run.Workflow)
	}
	for i := range queue.Rows {
		row := &queue.Rows[i]
		row.Title, row.Reason = terminalText(row.Title), terminalText(row.Reason)
		for j := range row.Blockers {
			row.Blockers[j].Title = terminalText(row.Blockers[j].Title)
		}
	}
	return queue
}

// queuesOfCurrentProject keeps the queues whose daemon loaded this project's
// own config file.
func queuesOfCurrentProject(queues []globalQueue) ([]globalQueue, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	home, _ := os.UserHomeDir()
	file, err := config.FindProject(cwd, home)
	if err != nil {
		return nil, err
	}
	if file == "" {
		return nil, usageError{fmt.Errorf("--project needs a project config (%s at or below your home)", config.ProjectConfigRel)}
	}
	want := projectDirOf(file)
	kept := []globalQueue{}
	for _, q := range queues {
		if q.ProjectDir == want {
			kept = append(kept, q)
		}
	}
	return kept, nil
}

func globalCell(value string) string { return strings.Join(strings.Fields(terminalText(value)), " ") }

func discoverQueues(ctx context.Context, dirs []string) ([]globalQueue, error) {
	type queueSource struct {
		stateapi.Endpoint
		index int
	}
	var sources []queueSource
	queues := make([]globalQueue, 0)
	seen := make(map[string]bool)
	for _, dir := range dirs {
		resolved, err := filepath.Abs(dir)
		if err != nil {
			return nil, err
		}
		canonical, err := filepath.EvalSymlinks(resolved)
		if err == nil {
			resolved = canonical
		} else if !errors.Is(err, os.ErrNotExist) {
			queues = append(queues, globalQueue{StateDir: resolved, Rows: []httpstate.QueueRowDTO{}, Error: "could not resolve state directory"})
			continue
		}
		if seen[resolved] {
			continue
		}
		seen[resolved] = true
		first := len(queues)
		locals, err := appendGlobalSnapshots(ctx, resolved, &queues)
		if err != nil {
			queues = append(queues, globalQueue{StateDir: resolved, Rows: []httpstate.QueueRowDTO{}, Error: "could not scan live snapshots"})
		}
		found, err := stateapi.Endpoints(ctx, resolved)
		if err != nil {
			// Snapshot rows still report their active runs and unavailable
			// readiness. Name the directory when there is no instance row.
			if first == len(queues) {
				queues = append(queues, globalQueue{StateDir: resolved, Rows: []httpstate.QueueRowDTO{}, Error: "could not discover state API endpoints"})
			}
			continue
		}
		attached := make(map[string]bool, len(found))
		for _, endpoint := range found {
			if attached[endpoint.Instance] {
				continue
			}
			index := len(queues)
			if local, ok := locals[endpoint.Instance]; ok {
				if endpoint.Identity != "" && (endpoint.Identity != local.identity || endpoint.PID != local.pid) {
					// A restart between reads must not combine the old
					// endpoint with the new process's runs.
					continue
				}
				index = local.index
			} else {
				queues = append(queues, globalQueue{StateDir: resolved, Instance: endpoint.Instance, Rows: []httpstate.QueueRowDTO{}})
			}
			attached[endpoint.Instance] = true
			sources = append(sources, queueSource{Endpoint: endpoint, index: index})
		}
	}
	var group errgroup.Group
	group.SetLimit(12)
	for _, source := range sources {
		group.Go(func() error {
			queue := &queues[source.index]
			queue.ConfigPath, queue.ProjectDir = canonicalConfigPath(source.ConfigPath)
			queue.Error = "could not read queue"
			client, err := stateapi.NewClient(source.Endpoint, stateapi.WithAttempts(1))
			if err != nil {
				return nil
			}
			response, err := client.Queue(ctx)
			if err == nil {
				queue.Machine = response.Daemon.Machine
				if response.Rows != nil {
					queue.Rows = response.Rows
				}
				queue.Error = ""
			}
			return nil
		})
	}
	_ = group.Wait()
	return queues, nil
}

// canonicalConfigPath returns the daemon's config path and its project folder,
// resolving links so it compares equal to what FindProject returns.
func canonicalConfigPath(path string) (cfgPath, project string) {
	if path == "" {
		return "", ""
	}
	if r, err := filepath.EvalSymlinks(path); err == nil {
		path = r
	}
	return path, projectDirOf(path)
}

type globalSnapshotSource struct {
	index    int
	pid      int
	identity string
}

func appendGlobalSnapshots(ctx context.Context, dir string, queues *[]globalQueue) (map[string]globalSnapshotSource, error) {
	live := stateapi.LiveDir(dir)
	entries, err := os.ReadDir(live)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	locals := make(map[string]globalSnapshotSource)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return locals, err
		}
		instance, ok := globalSnapshotInstance(entry.Name())
		if !ok || !entry.Type().IsRegular() {
			continue
		}
		snapshot, alive, err := daemon.ReadLive(filepath.Join(live, entry.Name()))
		if err != nil || !alive || len(snapshot.Stores) > 0 {
			continue // a combined snapshot repeats what its stores' own files say
		}
		queue := globalQueue{
			StateDir: dir, Instance: instance, Rows: []httpstate.QueueRowDTO{},
			Error: "queue readiness requires a live state API endpoint",
		}
		for _, run := range snapshot.Runs {
			id, phase := run.IssueID, globalCell(run.Phase)
			if id == "" || phase == "" || strings.HasPrefix(phase, "stopped:") {
				continue
			}
			queue.Runs = append(queue.Runs, globalRun{
				ID: id, Title: globalCell(run.Title), Phase: phase, Attempt: run.Attempt, Workflow: globalCell(run.Workflow),
			})
		}
		locals[instance] = globalSnapshotSource{index: len(*queues), pid: snapshot.PID, identity: snapshot.Identity}
		*queues = append(*queues, queue)
	}
	return locals, nil
}

func globalSnapshotInstance(name string) (string, bool) {
	instance, ok := strings.CutSuffix(name, ".json")
	if !ok || instance == "lambe" {
		return instance, ok
	}
	hash, ok := strings.CutPrefix(instance, "lambe-")
	if !ok || len(hash) != 12 {
		return "", false
	}
	_, err := hex.DecodeString(hash)
	return instance, err == nil
}
