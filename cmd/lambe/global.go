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
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/stateapi"
)

type globalQueue struct {
	StateDir string `json:"state_dir"`
	Instance string `json:"instance"`
	Machine  string `json:"machine,omitempty"`
	// ConfigPath is the config file the daemon loaded. ProjectDir is the
	// project folder when that file is a project-level .lambe/config.yaml,
	// and empty for a user-level or unknown config (the queue is then not
	// tied to one folder; see docs/OPERATIONS.md).
	ConfigPath string                  `json:"config_path,omitempty"`
	ProjectDir string                  `json:"project_dir,omitempty"`
	Rows       []httpstate.QueueRowDTO `json:"rows"`
	Runs       []globalRun             `json:"runs,omitempty"`
	Error      string                  `json:"error,omitempty"`
}

type globalRun struct {
	ID       string `json:"id"`
	Title    string `json:"title,omitempty"`
	Phase    string `json:"phase"`
	Attempt  int    `json:"attempt,omitempty"`
	Workflow string `json:"workflow,omitempty"`
}

func runGlobal(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("lambe global", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print all discovered queues as JSON")
	onlyProject := fs.Bool("project", false, "only queues of the project that holds the current directory")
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
	if len(dirs) == 0 {
		dirs = append(dirs, daemon.DefaultStateDir())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	queues, err := discoverQueues(ctx, dirs)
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
		if queue.Error != "" {
			say(table, "%s\t%s\t%s\t—\tunavailable\t%s\n", machine, instance, source, globalCell(queue.Error))
		} else if len(queue.Rows) == 0 && len(queue.Runs) == 0 {
			say(table, "%s\t%s\t%s\t—\tempty\t\n", machine, instance, source)
		}
		active := make(map[string]bool, len(queue.Runs))
		for _, run := range queue.Runs {
			active[run.ID] = true
			say(table, "%s\t%s\t%s\t%s\t%s\t%s\n", machine, instance, source, globalCell(run.ID), run.Phase, run.Title)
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
