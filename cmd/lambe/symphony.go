package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/mcp"
	"github.com/andrew-bierman/lambe/internal/symphony"
	"github.com/andrew-bierman/lambe/internal/tracker"
)

func runSymphony(ctx context.Context, cfg *config.Config, configPath string) error {
	if len(cfg.Workflows) != 0 {
		return usageError{fmt.Errorf("the Symphony profile takes one WORKFLOW.md")}
	}
	loader, err := symphony.NewLoader(cfg.WorkflowPath, symphony.OSEnv, nil)
	if err != nil {
		return fmt.Errorf("load Symphony workflow: %w", err)
	}
	wf := loader.Current()
	reader, workspace, err := symphonySettings(wf, filepath.Dir(cfg.WorkflowPath))
	if err != nil {
		return err
	}
	if _, err := exec.LookPath("bash"); err != nil {
		return fmt.Errorf("locate bash to start Codex: %w", err)
	}
	workflow, err := filepath.EvalSymlinks(cfg.WorkflowPath)
	if err != nil {
		return fmt.Errorf("resolve Symphony workflow identity: %w", err)
	}
	provider, err := json.Marshal(wf.TrackerProvider)
	if err != nil {
		return fmt.Errorf("encode Symphony tracker identity: %w", err)
	}
	owner := fmt.Sprintf("%x", sha256.Sum256(append([]byte(workflow+"\x00"), provider...)))
	if wf.WorkspaceRoot == "" {
		workspace = filepath.Join(workspace, owner[:16])
	}
	workspace, lock, err := reserveSymphonyWorkspace(workspace, owner)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()
	cfg.WorkspaceRoot = workspace
	cfg.Trackers = []config.Tracker{{Name: "symphony", Type: "symphony", Path: workflow}}
	opts := daemonOptions(cfg, configPath)
	opts.SymphonyProfile = true
	opts.SymphonyInitialWorkflow = wf
	opts.Wire = daemon.WireSymphony(cfg, reader, opts.Actor)
	d, err := daemon.New(opts)
	if err != nil {
		return err
	}
	return d.Run(ctx)
}

func symphonySettings(wf *symphony.Workflow, dir string) (tracker.SymphonyReader, string, error) {
	if wf.TrackerKind != "command" {
		return nil, "", fmt.Errorf("tracker.kind must be command in Symphony mode")
	}
	if len(wf.TrackerActiveStates) == 0 || len(wf.TrackerTerminalStates) == 0 {
		return nil, "", fmt.Errorf("the Symphony command tracker needs active_states and terminal_states")
	}
	for _, name := range wf.TrackerSecretEnv {
		if name == mcp.DepthEnvVar {
			return nil, "", fmt.Errorf("tracker environment variable %q is reserved by Lambe", name)
		}
		if value, present := os.LookupEnv(name); !present || strings.TrimSpace(value) == "" {
			return nil, "", fmt.Errorf("tracker credential environment variable %q is unset or blank", name)
		}
	}
	for _, active := range wf.TrackerActiveStates {
		for _, terminal := range wf.TrackerTerminalStates {
			if strings.EqualFold(string(active), string(terminal)) {
				return nil, "", fmt.Errorf("tracker state %q cannot be both active and terminal", active)
			}
		}
	}
	items, ok := wf.TrackerProvider["command"].([]any)
	if !ok || len(items) == 0 {
		return nil, "", fmt.Errorf("tracker.provider.command must be a non-empty argument list")
	}
	argv := make([]string, len(items))
	for i, item := range items {
		arg, ok := item.(string)
		if !ok || strings.ContainsRune(arg, 0) {
			return nil, "", fmt.Errorf("tracker.provider.command[%d] must be a string without NUL", i)
		}
		argv[i] = arg
	}
	cwd := dir
	if raw, ok := wf.TrackerProvider["cwd"]; ok {
		path, ok := raw.(string)
		if !ok || strings.TrimSpace(path) == "" {
			return nil, "", fmt.Errorf("tracker.provider.cwd must be a non-empty path")
		}
		var err error
		cwd, err = resolveSymphonyPath(dir, path)
		if err != nil {
			return nil, "", err
		}
	}
	root := wf.WorkspaceRoot
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return nil, "", errors.New("could not locate a private workspace directory; set workspace.root")
		}
		root = filepath.Join(home, ".local", "state", "lambe", "symphony_workspaces")
	}
	workspace, err := resolveSymphonyPath(dir, root)
	if err != nil {
		return nil, "", err
	}
	reader, err := tracker.NewSymphonyCommand(argv, cwd)
	return reader, workspace, err
}

func resolveSymphonyPath(dir, path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(path, "~"), "/"))
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	return filepath.Abs(path)
}
