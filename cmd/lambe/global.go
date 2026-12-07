package main

import (
	"context"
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
	Error      string                  `json:"error,omitempty"`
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
		_, err := fmt.Fprintln(out, "No live Lambe queues found. Enable stateapi on each daemon and check the state directories.")
		return err
	}
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	say(table, "HOST\tINSTANCE\tSTATE DIRECTORY\tTASK\tSTATE\tTITLE\n")
	for _, queue := range queues {
		machine, instance, source := globalCell(queue.Machine), globalCell(queue.Instance), globalCell(queue.StateDir)
		if queue.Error != "" {
			say(table, "%s\t%s\t%s\t—\tunavailable\t%s\n", machine, instance, source, globalCell(queue.Error))
		} else if len(queue.Rows) == 0 {
			say(table, "%s\t%s\t%s\t—\tempty\t\n", machine, instance, source)
		}
		for _, row := range queue.Rows {
			status := "ready"
			if row.Blocked {
				status = "blocked"
			}
			say(table, "%s\t%s\t%s\t%s\t%s\t%s\n", machine, instance, source, globalCell(row.ID), status, globalCell(row.Title))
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
		dir string
	}
	var endpoints []queueSource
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
			return nil, err
		}
		if seen[resolved] {
			continue
		}
		seen[resolved] = true
		found, err := stateapi.Endpoints(ctx, resolved)
		if err != nil {
			return nil, err
		}
		for _, endpoint := range found {
			endpoints = append(endpoints, queueSource{Endpoint: endpoint, dir: resolved})
		}
	}
	queues := make([]globalQueue, len(endpoints))
	var group errgroup.Group
	group.SetLimit(12)
	for i, endpoint := range endpoints {
		group.Go(func() error {
			queue := globalQueue{StateDir: endpoint.dir, Instance: endpoint.Instance, Rows: []httpstate.QueueRowDTO{}}
			queue.ConfigPath, queue.ProjectDir = canonicalConfigPath(endpoint.ConfigPath)
			client, err := stateapi.NewClient(endpoint.Endpoint, stateapi.WithAttempts(1))
			if err == nil {
				var response httpstate.QueueResponse
				response, err = client.Queue(ctx)
				if err == nil {
					queue.Machine, queue.Rows = response.Daemon.Machine, response.Rows
				}
			}
			if err != nil {
				queue.Error = "could not read queue"
			}
			queues[i] = queue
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
