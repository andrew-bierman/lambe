package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/httpstate"
	"github.com/andrew-bierman/lambe/internal/stateapi"
)

// scopeEnv isolates HOME and the working directory and returns the home, a
// project folder under it, and the user config path (not yet written).
func scopeEnv(t *testing.T) (home, project, userCfg string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("LAMBE_CONFIG", "")
	t.Setenv("LAMBE_STATE_DIR", t.TempDir())
	project = filepath.Join(home, "work", "proj")
	if err := os.MkdirAll(filepath.Join(project, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(project, "sub"))
	return home, project, config.DefaultPath()
}

func writeAt(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil { // beat the umask
		t.Fatal(err)
	}
}

func cfgYAML(tracker string) string {
	return "trackers:\n  - name: local\n    type: repo\n    path: " + quoteYAML(tracker) + "\n"
}

func configJSON(t *testing.T, args ...string) (int, configInfo) {
	t.Helper()
	var out, errb bytes.Buffer
	code := execute(append([]string{"config"}, append(args, "--json")...), strings.NewReader(""), &out, &errb)
	var info configInfo
	if code == 0 {
		if err := json.Unmarshal(out.Bytes(), &info); err != nil {
			t.Fatalf("bad json %q: %v", out.String(), err)
		}
	}
	return code, info
}

func evalPath(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestConfigPrecedenceFlagEnvProjectUser(t *testing.T) {
	home, project, userCfg := scopeEnv(t)
	tracker := t.TempDir()
	writeAt(t, userCfg, cfgYAML(tracker), 0o600)

	// user level only
	_, info := configJSON(t, "path")
	if info.Level != configFromUser || info.Path != userCfg || info.ProjectPath != "" {
		t.Fatalf("user level: %+v", info)
	}
	// project beats user, found from a subfolder
	projFile := filepath.Join(project, ".lambe", "config.yaml")
	writeAt(t, projFile, cfgYAML(tracker), 0o600)
	_, info = configJSON(t, "show")
	if info.Level != configFromProject || info.Path != evalPath(t, projFile) || info.ProjectDir != evalPath(t, project) {
		t.Fatalf("project level: %+v", info)
	}
	if info.Valid == nil || !*info.Valid || !strings.Contains(info.Summary, "trackers=1") {
		t.Fatalf("show must load the file: %+v", info)
	}
	// env beats project
	envFile := filepath.Join(home, "env.yaml")
	t.Setenv("LAMBE_CONFIG", envFile)
	if _, info = configJSON(t, "path"); info.Level != configFromEnv || info.Path != envFile {
		t.Fatalf("env level: %+v", info)
	}
	// flag beats env
	flagFile := filepath.Join(home, "flag.yaml")
	if _, info = configJSON(t, "path", "--config", flagFile); info.Level != configFromFlag || info.Path != flagFile {
		t.Fatalf("flag level: %+v", info)
	}
}

func TestConfigGlobalAndProjectFlagsPickOneLevel(t *testing.T) {
	_, project, userCfg := scopeEnv(t)
	tracker := t.TempDir()
	if code, _ := configJSON(t, "show", "--project"); code != exitUsage {
		t.Fatalf("--project with no project file: code %d", code)
	}
	if code, _ := configJSON(t, "show", "--global"); code != exitUsage {
		t.Fatalf("--global with no user file: code %d", code)
	}
	writeAt(t, userCfg, cfgYAML(tracker), 0o600)
	writeAt(t, filepath.Join(project, ".lambe", "config.yaml"), cfgYAML(tracker), 0o600)
	if _, info := configJSON(t, "show", "--global"); info.Level != configFromUser || info.Path != userCfg {
		t.Fatalf("--global: %+v", info)
	}
	if _, info := configJSON(t, "show", "--project"); info.Level != configFromProject {
		t.Fatalf("--project: %+v", info)
	}
	if code, _ := configJSON(t, "show", "--global", "--project"); code != exitUsage {
		t.Fatalf("mutually exclusive: code %d", code)
	}
}

func TestProjectConfigRefusedWhenWritableByOthers(t *testing.T) {
	_, project, userCfg := scopeEnv(t)
	writeAt(t, userCfg, cfgYAML(t.TempDir()), 0o600)
	writeAt(t, filepath.Join(project, ".lambe", "config.yaml"), cfgYAML(t.TempDir()), 0o666)
	var out, errb bytes.Buffer
	code := execute([]string{"config", "path"}, strings.NewReader(""), &out, &errb)
	if code == 0 || !strings.Contains(errb.String(), "group/world-writable") {
		t.Fatalf("unsafe project file must be refused, not skipped: code=%d err=%q", code, errb.String())
	}
}

func TestInitProjectWritesProjectFileAndUserFileStaysUntouched(t *testing.T) {
	_, project, userCfg := scopeEnv(t)
	t.Chdir(project)
	if err := os.Mkdir(filepath.Join(project, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := execute([]string{"init", "--project", "--non-interactive", "--tracker", project}, strings.NewReader(""), &out, &errb)
	if code != 0 {
		t.Fatalf("init --project: code=%d err=%q out=%q", code, errb.String(), out.String())
	}
	if _, err := os.Stat(filepath.Join(project, ".lambe", "config.yaml")); err != nil {
		t.Fatalf("project config not written: %v", err)
	}
	if _, err := os.Stat(userCfg); err == nil {
		t.Fatal("init --project must not write the user config")
	}
	if _, info := configJSON(t, "path"); info.Level != configFromProject {
		t.Fatalf("the new file must now be in effect: %+v", info)
	}
	if code := execute([]string{"init", "--project", "--global"}, strings.NewReader(""), &out, &errb); code != exitUsage {
		t.Fatalf("--project with --global: code %d", code)
	}
}

func TestGlobalReportsProjectDirAndProjectFilter(t *testing.T) {
	_, project, _ := scopeEnv(t)
	projFile := filepath.Join(project, ".lambe", "config.yaml")
	writeAt(t, projFile, cfgYAML(t.TempDir()), 0o600)
	stateDir := t.TempDir()
	const secret = "fixture-only-bearer"
	for name, cfg := range map[string]string{"in-project": projFile, "user-level": filepath.Join(t.TempDir(), "config.yaml")} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(httpstate.QueueResponse{SchemaVersion: 1, Rows: []httpstate.QueueRowDTO{{ID: name}}})
		}))
		t.Cleanup(server.Close)
		err := daemon.WriteStateAPIDescriptor(filepath.Join(stateapi.LiveDir(stateDir), "stateapi-"+name+".json"), daemon.StateAPIDescriptor{
			SchemaVersion: 1, Instance: name, Addr: server.Listener.Addr().String(), BearerToken: secret, ConfigPath: cfg,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	list := func(extra ...string) []globalQueue {
		var out bytes.Buffer
		if err := runGlobal(append([]string{"--json", "--state-dir", stateDir}, extra...), &out); err != nil {
			t.Fatal(err)
		}
		var qs []globalQueue
		if err := json.Unmarshal(out.Bytes(), &qs); err != nil {
			t.Fatal(err)
		}
		return qs
	}
	all := list()
	if len(all) != 2 {
		t.Fatalf("machine-wide view must list every queue: %+v", all)
	}
	for _, q := range all {
		want := ""
		if q.Instance == "in-project" {
			want = evalPath(t, project)
		}
		if q.ProjectDir != want {
			t.Errorf("%s: project_dir %q, want %q", q.Instance, q.ProjectDir, want)
		}
	}
	only := list("--project")
	if len(only) != 1 || only[0].Instance != "in-project" {
		t.Fatalf("--project must keep only this project's queues: %+v", only)
	}
	if err := os.Remove(projFile); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := runGlobal([]string{"--project", "--state-dir", stateDir}, &out); err == nil {
		t.Fatal("--project without a project config must be a usage error")
	}
}
