package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/httpstate"
)

// configInfo is the machine-readable form of `lambe config path|show -json`.
type configInfo struct {
	// Level is the level that chose Path: flag, env, project, user, or none.
	Level string `json:"level"`
	// Path is the config file in effect; empty when there is none.
	Path string `json:"path"`
	// UserPath is where the user-level file lives, whether or not it exists.
	UserPath   string `json:"user_path"`
	UserExists bool   `json:"user_exists"`
	// ProjectPath is the project-level file that applies here; empty when none.
	ProjectPath string `json:"project_path,omitempty"`
	// ProjectDir is the folder that holds ProjectPath.
	ProjectDir string `json:"project_dir,omitempty"`
	// Valid and Error report whether Path loads; Summary is its startup summary.
	Valid   *bool  `json:"valid,omitempty"`
	Error   string `json:"error,omitempty"`
	Summary string `json:"summary,omitempty"`
	// Config carries the structured non-secret runtime summary when show loads
	// a valid configuration, matching GET /api/v1/config and lambe_config.
	Config *httpstate.ConfigSummaryDTO `json:"config,omitempty"`
}

// projectDirOf returns the project folder for a project-level config path
// (<dir>/.lambe/config.yaml), or "" for any other path.
func projectDirOf(path string) string {
	if path == "" || filepath.Base(path) != filepath.Base(config.ProjectConfigRel) ||
		filepath.Base(filepath.Dir(path)) != filepath.Dir(config.ProjectConfigRel) {
		return ""
	}
	return filepath.Dir(filepath.Dir(path))
}

// runConfig is read-only: it reports which file is in effect and at which
// level, and never creates or edits a config.
func runConfig(args []string, out io.Writer) error {
	if len(args) == 0 || (args[0] != "path" && args[0] != "show") {
		return usageError{errors.New("usage: lambe config path|show [--global|--project] [--config FILE] [--json]")}
	}
	sub := args[0]
	fs := flag.NewFlagSet("lambe config "+sub, flag.ContinueOnError)
	configFile := fs.String("config", "", configFlagHelp)
	asJSON := fs.Bool("json", false, "print JSON")
	global := fs.Bool("global", false, "use only the user-level file")
	project := fs.Bool("project", false, "use only the project-level file")
	if err := parseFlags(fs, args[1:]); err != nil {
		return err
	}
	if err := noArgs(fs); err != nil {
		return err
	}
	if *global && *project || (*global || *project) && *configFile != "" {
		return usageError{errors.New("--global, --project and --config are mutually exclusive")}
	}

	cwd, _ := os.Getwd()
	home, _ := os.UserHomeDir()
	info := configInfo{UserPath: config.DefaultPath()}
	_, statErr := os.Stat(info.UserPath)
	info.UserExists = statErr == nil
	projectFile, projErr := config.FindProject(cwd, home)
	info.ProjectPath, info.ProjectDir = projectFile, projectDirOf(projectFile)

	switch {
	case *project:
		if projErr != nil {
			return projErr
		}
		if projectFile == "" {
			return usageError{fmt.Errorf("no project config here (looked for %s at or below your home)", config.ProjectConfigRel)}
		}
		info.Level, info.Path = configFromProject, projectFile
	case *global:
		if !info.UserExists {
			return usageError{fmt.Errorf("no user config at %s (run lambe init --global)", info.UserPath)}
		}
		info.Level, info.Path = configFromUser, info.UserPath
	default:
		path, level, err := resolveConfigPath(*configFile)
		if err != nil {
			return err
		}
		info.Level, info.Path = level, path
	}
	if sub == "show" && info.Path != "" {
		ok := true
		cfg, err := config.Load(config.Options{File: info.Path})
		if err != nil {
			ok, info.Error = false, err.Error()
		} else {
			info.Summary = cfg.Summary()
			machine, actor := hostIdentity(cfg)
			summary := daemon.ConfigSummary(cfg, machine, actor)
			info.Config = &summary
		}
		info.Valid = &ok
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetEscapeHTML(false)
		return enc.Encode(info)
	}
	return printConfigInfo(out, info)
}

func printConfigInfo(out io.Writer, info configInfo) error {
	effective := "none (built-in defaults)"
	if info.Path != "" {
		effective = fmt.Sprintf("%s (%s)", info.Path, info.Level)
	}
	user := info.UserPath
	if !info.UserExists {
		user += " (missing)"
	}
	project := "none"
	if info.ProjectPath != "" {
		project = info.ProjectPath
	}
	say(out, "config:  %s\nuser:    %s\nproject: %s\n", effective, user, project)
	switch {
	case info.Valid != nil && *info.Valid:
		say(out, "valid:   %s\n", info.Summary)
	case info.Valid != nil:
		say(out, "invalid: %s\n", info.Error)
	}
	return nil
}
