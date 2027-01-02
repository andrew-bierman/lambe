package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"github.com/andrew-bierman/lambe/internal/config"
	"github.com/andrew-bierman/lambe/internal/daemon"
	"github.com/andrew-bierman/lambe/internal/proc"
	"github.com/andrew-bierman/lambe/internal/symphony"
)

// doctorFixture is a complete, healthy setup in temp dirs. Tests break one
// piece at a time.
type doctorFixture struct {
	env        doctorEnv
	configPath string
	tracker    string
	cfg        *config.Config
}

func newDoctorFixture(t *testing.T, extraConfig string) *doctorFixture {
	t.Helper()
	dir := t.TempDir()
	tracker := filepath.Join(dir, "proj")
	formulas := filepath.Join(tracker, ".beads", "formulas")
	if err := os.MkdirAll(formulas, 0o750); err != nil {
		t.Fatal(err)
	}
	gateTOML := "formula = \"g\"\nversion = 1\ntype = \"workflow\"\n[gate]\ntype = \"shell\"\ncommand = \"true\"\n"
	must(t, os.WriteFile(filepath.Join(formulas, "g.formula.toml"), []byte(gateTOML), 0o600))
	must(t, os.WriteFile(filepath.Join(tracker, ".beads", "metadata.json"), []byte("{}"), 0o600))
	must(t, os.WriteFile(filepath.Join(tracker, "WORKFLOW.md"), []byte(workflowTemplate), 0o600))
	cfgPath := filepath.Join(dir, "config.yaml")
	yaml := "harness: acp\nacp:\n  command: [\"sh\"]\nworkflow_path: " + filepath.Join(tracker, "WORKFLOW.md") +
		"\ntrackers:\n  - name: local\n    type: repo\n    path: " + tracker + "\n" + extraConfig
	must(t, os.WriteFile(cfgPath, []byte(yaml), 0o600))
	cfg, err := config.Load(config.Options{File: cfgPath, Env: []string{}})
	must(t, err)

	fake := &fakeSys{reply: func(name string, _ []string) (string, error) {
		if name == "bd" || strings.HasSuffix(name, "/bd") {
			return "bd version 1.4.0 (abc)\n", nil
		}
		return "", errors.New("not loaded")
	}}
	return &doctorFixture{configPath: cfgPath, tracker: tracker, cfg: cfg, env: doctorEnv{
		sys:       fake.env("linux", filepath.Join(dir, "home")),
		stateDir:  filepath.Join(dir, "state"),
		now:       time.Now,
		lookPath:  func(string) (string, error) { return "/fake/bd", nil },
		getenv:    func(string) string { return "" },
		rexRunner: func(context.Context, string, ...string) (string, int, error) { return "", 4, errors.New("absent") },
	}}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func statuses(rs []checkResult) map[string]string {
	m := map[string]string{}
	for _, r := range rs {
		m[r.Name] = r.Status
	}
	return m
}

func TestDoctorMissingConfigFailsAndStops(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "")
	var out bytes.Buffer
	err := runDoctor([]string{"-config", filepath.Join(t.TempDir(), "nope.yaml")}, f.env, &out)
	if !errors.Is(err, errDoctorFailed) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(out.String(), "lambe init") {
		t.Errorf("no fix hint: %s", out.String())
	}
}

func TestDoctorHealthyStaticSetup(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "")
	got := statuses(diagnose(context.Background(), f.env, f.configPath))
	for _, name := range []string{"config", "workflow", "tracker", "gates", "bd", "harness"} {
		if got[name] != statusOK {
			t.Errorf("%s = %q, want ok (all: %v)", name, got[name], got)
		}
	}
	if got["daemon"] != statusWarn {
		t.Errorf("never-run daemon = %q, want warn", got["daemon"])
	}
	if got["service"] != statusWarn {
		t.Errorf("uninstalled service = %q, want warn", got["service"])
	}
	if got["rex"] != statusSkip || got["stateapi"] != statusSkip {
		t.Errorf("optional checks should skip: %v", got)
	}
}

func TestDoctorChecksCommandTrackerWithoutBeads(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "")
	must(t, os.Rename(filepath.Join(f.tracker, ".beads"), filepath.Join(f.tracker, ".lambe")))

	const adapter = `IFS= read -r request || exit 1
case "$request" in
    *'"method":"capabilities"'*) printf '%s\n' '{"version":1,"result":{}}' ;;
    *) exit 2 ;;
esac`
	command, err := json.Marshal([]string{"/bin/sh", "-c", adapter})
	must(t, err)
	data, err := os.ReadFile(f.configPath)
	must(t, err)
	cfg := strings.Replace(string(data), "    type: repo\n", "    type: command\n    command: "+string(command)+"\n", 1)
	must(t, os.WriteFile(f.configPath, []byte(cfg), 0o600)) // #nosec G703 -- test config path created under t.TempDir.

	lookPath := f.env.lookPath
	f.env.lookPath = func(name string) (string, error) {
		if name == "bd" {
			t.Error("doctor checked for bd with a command tracker configured")
			return "", errors.New("bd unavailable")
		}
		return lookPath(name)
	}
	var out bytes.Buffer
	if err := runDoctor([]string{"--json", "--config", f.configPath}, f.env, &out); err != nil {
		t.Fatalf("doctor: %v\n%s", err, out.String())
	}
	var report []checkResult
	must(t, json.Unmarshal(out.Bytes(), &report))
	got := statuses(report)
	for _, name := range []string{"tracker", "gates"} {
		if got[name] != statusOK {
			t.Errorf("%s = %q, want ok (all: %v)", name, got[name], got)
		}
	}
	if got["bd"] != "" {
		t.Errorf("unexpected bd check in command tracker setup: %v", got)
	}
}

func TestDoctorFlagsBrokenPieces(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "")
	must(t, os.WriteFile(f.cfg.WorkflowPath, []byte("---\nhooks: [unclosed\n---\nbody"), 0o600))
	must(t, os.Remove(filepath.Join(f.tracker, ".beads", "formulas", "g.formula.toml")))
	f.env.lookPath = func(string) (string, error) { return "", errors.New("not found") }
	got := statuses(diagnose(context.Background(), f.env, f.configPath))
	for _, name := range []string{"workflow", "gates", "bd"} {
		if got[name] != statusFail {
			t.Errorf("%s = %q, want fail (all: %v)", name, got[name], got)
		}
	}
	for _, r := range diagnose(context.Background(), f.env, f.configPath) {
		if r.Name == "gates" && (!strings.Contains(r.Fix, "[gate]") || !strings.Contains(r.Fix, "type = \"shell\"") || !strings.Contains(r.Fix, "command =")) {
			t.Errorf("gates fix should show a complete gate example, got %q", r.Fix)
		}
	}
}

func TestDoctorRejectsStubBeadsDir(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "")
	must(t, os.Remove(filepath.Join(f.tracker, ".beads", "metadata.json")))

	results := diagnose(context.Background(), f.env, f.configPath)
	for _, r := range results {
		if r.Name == "tracker" {
			if r.Status != statusFail {
				t.Fatalf("tracker status = %q, want fail (%+v)", r.Status, r)
			}
			if !strings.Contains(r.Fix, "bd init") {
				t.Errorf("tracker fix = %q, want bd init guidance", r.Fix)
			}
			return
		}
	}
	t.Fatalf("missing tracker result in %+v", results)
}

// holdLock takes the daemon's exclusive state lock the way the daemon does.
func holdLock(t *testing.T, f *doctorFixture) {
	t.Helper()
	lock, err := daemon.AcquireStateLock(filepath.Join(f.env.stateDir, daemon.InstanceLockName(f.cfg)))
	must(t, err)
	t.Cleanup(func() { _ = lock.Release() })
}

func writeLive(t *testing.T, f *doctorFixture, pid int, identity string, runs []daemon.LiveRun) {
	t.Helper()
	path := daemon.LivePath(f.env.stateDir, f.cfg)
	must(t, os.MkdirAll(filepath.Dir(path), 0o700))
	data, err := json.Marshal(daemon.LiveSnapshot{PID: pid, Identity: identity, UpdatedAt: time.Now(), Runs: runs})
	must(t, err)
	must(t, os.WriteFile(path, data, 0o600))
}

func liveRun(id string, quietFor time.Duration) daemon.LiveRun {
	at := time.Now().Add(-quietFor)
	return daemon.LiveRun{Progress: symphony.Progress{IssueID: id}, UpdatedAt: at, LastOutputAt: at}
}

func TestDoctorLiveDaemonStallDetection(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "") // silence_timeout defaults to 10m
	identity, err := proc.ProcessIdentity(os.Getpid())
	must(t, err)
	holdLock(t, f)

	cases := []struct {
		name  string
		quiet time.Duration
		want  string
	}{
		{"fresh", 5 * time.Second, statusOK},
		{"half timeout", 6 * time.Minute, statusWarn},
		{"past timeout", 15 * time.Minute, statusFail},
	}
	for _, tc := range cases {
		writeLive(t, f, os.Getpid(), identity, []daemon.LiveRun{liveRun("x-1", tc.quiet)})
		got := statuses(diagnose(context.Background(), f.env, f.configPath))
		if got["daemon"] != statusOK {
			t.Fatalf("%s: daemon = %q", tc.name, got["daemon"])
		}
		if got["progress"] != tc.want {
			t.Errorf("%s: progress = %q, want %q", tc.name, got["progress"], tc.want)
		}
	}
}

func TestDoctorDeadDaemonWithUnfinishedRunsFails(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "")
	writeLive(t, f, 999999, "gone", []daemon.LiveRun{liveRun("x-1", time.Minute)})
	if got := statuses(diagnose(context.Background(), f.env, f.configPath))["daemon"]; got != statusFail {
		t.Errorf("daemon = %q, want fail", got)
	}
}

func TestLockHeld(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "x.lock")
	if held, exists := lockHeld(path); held || exists {
		t.Errorf("missing file: held=%v exists=%v", held, exists)
	}
	f, err := os.Create(path) //nolint:gosec // G304: test temp path
	must(t, err)
	defer func() { _ = f.Close() }()
	if held, exists := lockHeld(path); held || !exists {
		t.Errorf("unlocked: held=%v exists=%v", held, exists)
	}
	fl := flock.New(path, flock.SetFlag(os.O_CREATE|os.O_RDWR), flock.SetPermissions(0o600))
	locked, err := fl.TryLock()
	must(t, err)
	if !locked {
		t.Fatal("failed to acquire test lock")
	}
	defer func() { _ = fl.Unlock() }()
	if held, _ := lockHeld(path); !held {
		t.Error("lock not detected")
	}
}

func TestDoctorServiceChecks(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "")
	unitPath := f.env.sys.unitPath("systemd", "")
	must(t, os.MkdirAll(filepath.Dir(unitPath), 0o750))
	must(t, os.WriteFile(unitPath, []byte("ExecStart=lambe run --config "+f.configPath), 0o600))

	state := "inactive"
	f.env.sys.Run = func(_ context.Context, name string, _ ...string) (string, error) {
		if name == "systemctl" {
			return state + "\n", errors.New("exit")
		}
		return "bd version 1.4.0\n", nil
	}
	if got := checkService(context.Background(), f.env, f.configPath, f.cfg); got.Status != statusFail {
		t.Errorf("inactive unit = %q, want fail", got.Status)
	}
	state = "active"
	if got := checkService(context.Background(), f.env, f.configPath, f.cfg); got.Status != statusOK {
		t.Errorf("active unit = %+v, want ok", got)
	}
	if got := checkService(context.Background(), f.env, "/some/other.yaml", f.cfg); got.Status != statusWarn {
		t.Errorf("config mismatch = %q, want warn", got.Status)
	}
}

func TestDoctorServiceChecksWindows(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "")
	fw := &fakeWinService{}
	f.env.sys = fw.env(f.env.sys.Home)

	if got := checkService(context.Background(), f.env, f.configPath, f.cfg); got.Status != statusWarn {
		t.Errorf("not installed = %+v, want warn", got)
	}
	fw.installed = true
	if got := checkService(context.Background(), f.env, f.configPath, f.cfg); got.Status != statusFail || !strings.Contains(got.Fix, "Windows Event Log") {
		t.Errorf("stopped = %+v, want fail mentioning Windows Event Log", got)
	}
	fw.running = true
	if got := checkService(context.Background(), f.env, f.configPath, f.cfg); got.Status != statusOK {
		t.Errorf("running = %+v, want ok", got)
	}
}

func TestDoctorStateAPI(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "stateapi:\n  enable: true\n")
	if got := checkStateAPI(context.Background(), f.env, f.cfg); got.Status != statusWarn {
		t.Errorf("no descriptor = %q, want warn", got.Status)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	desc := daemon.StateAPIDescriptor{SchemaVersion: 1, Addr: strings.TrimPrefix(srv.URL, "http://"), BearerToken: "tok", PID: os.Getpid()}
	must(t, daemon.WriteStateAPIDescriptor(daemon.StateAPIPath(f.env.stateDir, f.cfg), desc))
	if got := checkStateAPI(context.Background(), f.env, f.cfg); got.Status != statusOK {
		t.Errorf("live API = %+v, want ok", got)
	}
	desc.BearerToken = "wrong"
	must(t, daemon.WriteStateAPIDescriptor(daemon.StateAPIPath(f.env.stateDir, f.cfg), desc))
	if got := checkStateAPI(context.Background(), f.env, f.cfg); got.Status != statusFail {
		t.Errorf("rejected token = %q, want fail", got.Status)
	}
	desc.Addr = "10.0.0.1:80"
	must(t, daemon.WriteStateAPIDescriptor(daemon.StateAPIPath(f.env.stateDir, f.cfg), desc))
	if got := checkStateAPI(context.Background(), f.env, f.cfg); got.Status != statusFail || !strings.Contains(got.Detail, "loopback") {
		t.Errorf("non-loopback = %+v", got)
	}
}

func TestDoctorJSONOutputAndRex(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "")
	f.env.getenv = func(k string) string {
		if k == "REX_SESSION" {
			return "s1"
		}
		return ""
	}
	var out bytes.Buffer
	_ = runDoctor([]string{"-json", "-config", f.configPath}, f.env, &out)
	var rs []checkResult
	must(t, json.Unmarshal(out.Bytes(), &rs))
	if got := statuses(rs)["rex"]; got != statusOK {
		t.Errorf("rex = %q, want ok", got)
	}
}

func doctorResult(t *testing.T, rs []checkResult, name string) checkResult {
	t.Helper()
	for _, r := range rs {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("no %q check in %+v", name, rs)
	return checkResult{}
}

func TestDoctorIdentityPrintsActorAndWarnsOnGenericHostnames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		host       string
		extra      string
		wantStatus string
		wantActor  string
	}{
		{"studio-east.local", "", statusOK, "lambe@studio-east"},
		{"localhost", "", statusWarn, "lambe@localhost"},
		{"MacBook-Pro.local", "", statusWarn, "lambe@MacBook-Pro"},
		{"macbook", "", statusWarn, "lambe@macbook"},
		{"localhost", "machine: east-1\n", statusOK, "lambe@east-1"},
		{"localhost", "actor: lambe@desk\n", statusOK, "lambe@desk"},
	} {
		f := newDoctorFixture(t, tc.extra)
		f.env.hostname = func() (string, error) { return tc.host, nil }
		r := doctorResult(t, diagnose(context.Background(), f.env, f.configPath), "identity")
		if r.Status != tc.wantStatus || !strings.Contains(r.Detail, "actor "+tc.wantActor) {
			t.Errorf("host %q extra %q: identity = %+v, want %s with actor %s", tc.host, tc.extra, r, tc.wantStatus, tc.wantActor)
		}
		if tc.wantStatus == statusWarn && !strings.Contains(r.Fix, "machine") {
			t.Errorf("host %q: warning needs a machine fix, got %q", tc.host, r.Fix)
		}
	}
}

func TestDoctorWarnsOnNodeIDAgainstSharedServer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mode   string
		nodeID string
		want   string
	}{
		{"embedded", "east-1", statusOK},
		{"server", "", statusOK},
		{"server", "east-1", statusWarn},
	} {
		f := newDoctorFixture(t, "")
		f.env.hostname = func() (string, error) { return "studio-east", nil }
		must(t, os.WriteFile(filepath.Join(f.tracker, ".beads", "metadata.json"), []byte(`{"dolt_mode":"`+tc.mode+`"}`), 0o600))
		f.env.getenv = func(k string) string {
			if k == "BEADS_NODE_ID" {
				return tc.nodeID
			}
			return ""
		}
		r := doctorResult(t, diagnose(context.Background(), f.env, f.configPath), "identity")
		if r.Status != tc.want {
			t.Errorf("mode %s node_id %q: identity = %+v, want %s", tc.mode, tc.nodeID, r, tc.want)
		}
		if tc.want == statusWarn && !strings.Contains(r.Detail, "node_id") {
			t.Errorf("warning must name node_id: %+v", r)
		}
	}
}

// The daemon's own limits win over the config file, which may have been edited
// without a reload.
func TestDoctorLoopUsesTheDaemonsLimits(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "supervisor:\n  silence_timeout: 1m\n")
	slow := *f.cfg
	slow.Supervisor.TickSeconds = 180
	for _, tc := range []struct {
		name   string
		age    time.Duration
		limits daemon.LoopLimits
		want   string
	}{
		{"slow tick", 180 * time.Second, daemon.ConfigLoopLimits(&slow), statusOK},
		{"slow tick, stopped", 20 * time.Minute, daemon.ConfigLoopLimits(&slow), statusFail},
		{"older daemon", 180 * time.Second, daemon.LoopLimits{}, statusFail},
	} {
		snap := daemon.LiveSnapshot{TickAt: f.env.now().Add(-tc.age), LoopLimits: tc.limits}
		if r := checkLoop(f.env, f.cfg, snap); r.Status != tc.want {
			t.Errorf("%s: loop = %+v, want %s", tc.name, r, tc.want)
		}
	}
}

func TestDoctorFlagsStaleLoopTickOnLiveDaemon(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "") // tick 10s, silence 10m => cycle bound 5m
	identity, err := proc.ProcessIdentity(os.Getpid())
	must(t, err)
	holdLock(t, f)
	for _, tc := range []struct {
		name string
		age  time.Duration
		want string
	}{
		{"fresh", 5 * time.Second, statusOK},
		{"wedged", 30 * time.Minute, statusFail},
		{"legacy snapshot without tick_at", -1, statusSkip},
	} {
		snap := daemon.LiveSnapshot{PID: os.Getpid(), Identity: identity, UpdatedAt: time.Now()}
		if tc.age >= 0 {
			snap.TickAt = time.Now().Add(-tc.age)
		}
		path := daemon.LivePath(f.env.stateDir, f.cfg)
		must(t, os.MkdirAll(filepath.Dir(path), 0o700))
		data, err := json.Marshal(snap)
		must(t, err)
		must(t, os.WriteFile(path, data, 0o600))
		r := doctorResult(t, diagnose(context.Background(), f.env, f.configPath), "loop")
		if r.Status != tc.want {
			t.Errorf("%s: loop = %+v, want %s", tc.name, r, tc.want)
		}
	}
}

func TestDoctorProgressUsesConfiguredStallAfter(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "supervisor:\n  stall_after: 1m\n")
	identity, err := proc.ProcessIdentity(os.Getpid())
	must(t, err)
	holdLock(t, f)
	writeLive(t, f, os.Getpid(), identity, []daemon.LiveRun{liveRun("x-1", 2*time.Minute)})
	if got := statuses(diagnose(context.Background(), f.env, f.configPath))["progress"]; got != statusWarn {
		t.Errorf("progress at 2m quiet with stall_after 1m = %q, want warn", got)
	}
}

func TestDoctorIgnoresFinishedRuns(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "")
	identity, err := proc.ProcessIdentity(os.Getpid())
	must(t, err)
	holdLock(t, f)
	done := liveRun("x-1", 53*time.Minute)
	done.Phase = "stopped: gate green"
	writeLive(t, f, os.Getpid(), identity, []daemon.LiveRun{done})
	r := doctorResult(t, diagnose(context.Background(), f.env, f.configPath), "progress")
	if r.Status != statusOK || !strings.Contains(r.Detail, "no active runs") {
		t.Errorf("progress with only a finished run = %+v, want ok and no active runs", r)
	}
}

func TestDoctorStateAPIPortInUse(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer func() { _ = ln.Close() }()
	f := newDoctorFixture(t, "stateapi:\n  enable: true\n  addr: \""+ln.Addr().String()+"\"\n")
	got := checkStateAPI(context.Background(), f.env, f.cfg)
	if got.Status != statusWarn || !strings.Contains(got.Detail, "already in use") {
		t.Errorf("busy port = %+v, want warn naming the port conflict", got)
	}
}

func TestCheckBDLatency(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".beads"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".beads", "metadata.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Trackers: []config.Tracker{{Name: "hub", Path: dir}}}
	env := func(listD, metaD time.Duration, err error) doctorEnv {
		return doctorEnv{
			lookPath: func(string) (string, error) { return "/bin/bd", nil },
			timeBD: func(_ context.Context, _, _ string, args ...string) (time.Duration, error) {
				if slices.Contains(args, "--metadata-field") {
					return metaD, err
				}
				return listD, err
			},
		}
	}
	tests := []struct {
		name       string
		listD      time.Duration
		metaD      time.Duration
		err        error
		wantStatus string
		wantDetail string
	}{
		{"fast hub", time.Second, 2 * time.Second, nil, statusOK, "metadata query 2s"},
		{"slow metadata scan", time.Second, 13 * time.Second, nil, statusWarn, "over 5s: metadata query"},
		{"slow everything", 8 * time.Second, 13 * time.Second, nil, statusWarn, "over 5s: list, metadata query"},
		{"probe failure", 0, 0, errors.New("boom"), statusWarn, "failed: boom"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := checkBDLatency(t.Context(), env(tt.listD, tt.metaD, tt.err), cfg)
			if len(got) != 1 || got[0].Status != tt.wantStatus || !strings.Contains(got[0].Detail, tt.wantDetail) {
				t.Fatalf("result = %+v, want %s containing %q", got, tt.wantStatus, tt.wantDetail)
			}
			if tt.wantStatus == statusWarn && tt.err == nil && !strings.Contains(got[0].Fix, "server mode") {
				t.Errorf("fix %q does not recommend server mode", got[0].Fix)
			}
		})
	}
	if got := checkBDLatency(t.Context(), doctorEnv{lookPath: func(string) (string, error) { return "bd", nil }}, cfg); got != nil {
		t.Errorf("no probe seam must skip the check, got %+v", got)
	}
}

// TestCheckBDLatencySkipsServerMode: a hub already on a Dolt server must not
// be told to move to one.
func TestCheckBDLatencySkipsServerMode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".beads"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".beads", "metadata.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".beads", "metadata.json"), []byte(`{"dolt_mode":"server"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Trackers: []config.Tracker{{Name: "hub", Path: dir}}}
	e := doctorEnv{
		lookPath: func(string) (string, error) { return "bd", nil },
		timeBD: func(context.Context, string, string, ...string) (time.Duration, error) {
			t.Fatal("server-mode hub must not be probed")
			return 0, nil
		},
	}
	if got := checkBDLatency(t.Context(), e, cfg); got != nil {
		t.Fatalf("got %+v, want no result", got)
	}
}

func TestParseUnit(t *testing.T) {
	t.Parallel()
	plist, err := renderUnit("launchd", unitParams{Binary: "/b/lambe", Config: "/c/a&b.yaml", Path: "/x:/y", Log: "/l", Label: "l"})
	must(t, err)
	systemd, err := renderUnit("systemd", unitParams{Binary: "/b/lambe", Config: "/c/cfg.yaml", Path: "/x:/y"})
	must(t, err)
	for _, tc := range []struct{ name, unit, cfg, path string }{
		{"plist", plist, "/c/a&b.yaml", "/x:/y"},
		{"systemd", systemd, "/c/cfg.yaml", "/x:/y"},
		{"handwritten", "<string>-config</string>\n<string>/h/lambe.yaml</string>", "/h/lambe.yaml", ""},
	} {
		cfg, path := parseUnit(tc.unit)
		if cfg != tc.cfg || path != tc.path {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", tc.name, cfg, path, tc.cfg, tc.path)
		}
	}
}

func TestDoctorServiceReportsUnitConfigAndPATH(t *testing.T) {
	t.Parallel()
	f := newDoctorFixture(t, "")
	f.env.sys.Run = func(context.Context, string, ...string) (string, error) { return "active\n", nil }
	unitPath := f.env.sys.unitPath("systemd", "")
	must(t, os.MkdirAll(filepath.Dir(unitPath), 0o750))
	write := func(cfg, path string) {
		unit, err := renderUnit("systemd", unitParams{Binary: "/b/lambe", Config: cfg, Path: path})
		must(t, err)
		must(t, os.WriteFile(unitPath, []byte(unit), 0o600))
	}

	write(f.configPath+"-other", "/usr/bin") // prefix of the real path must not count as a match
	got := checkService(context.Background(), f.env, f.configPath, f.cfg)
	if got.Status != statusWarn || !strings.Contains(got.Detail, f.configPath+"-other") || !strings.Contains(got.Fix, "--config "+f.configPath+"-other") {
		t.Errorf("config drift = %+v", got)
	}

	dir := t.TempDir()
	write(f.configPath, dir)
	argv, err := daemon.HarnessCommand(f.cfg)
	must(t, err)
	harness := argv[0]
	if got := checkService(context.Background(), f.env, f.configPath, f.cfg); got.Status != statusWarn || !strings.Contains(got.Detail, dir) {
		t.Errorf("harness missing from unit PATH = %+v", got)
	}
	must(t, os.WriteFile(filepath.Join(dir, harness), []byte("#!/bin/sh\n"), 0o600))
	must(t, os.Chmod(filepath.Join(dir, harness), 0o700)) // #nosec G302 -- test fixture must be executable
	if got := checkService(context.Background(), f.env, f.configPath, f.cfg); got.Status != statusOK {
		t.Errorf("harness on unit PATH = %+v, want ok", got)
	}
}

func TestServicePATHExtra(t *testing.T) {
	t.Parallel()
	got := servicePATH(t.TempDir(), nil, "/opt/custom:/usr/bin")
	if !strings.Contains(got, "/opt/custom") || strings.Count(got, "/usr/bin:")+strings.Count(got, "/usr/bin") > 2 {
		t.Errorf("PATH = %q", got)
	}
}

// fakeDoctorGH installs a fake gh for github-project doctor checks. Reads
// serve an empty project and the given status field options; calls are
// appended to calls.log so a test can tell whether a write escaped.
func fakeDoctorGH(t *testing.T, options []string, graphqlBody string) (callsPath string) {
	t.Helper()
	dir := t.TempDir()
	callsPath = filepath.Join(dir, "calls.log")
	items := `{"items":[]}`
	fields := `{"fields":[{"id":"PVTSSF_status","name":"Status","options":[`
	for i, name := range options {
		if i > 0 {
			fields += ","
		}
		raw, err := json.Marshal(name)
		must(t, err)
		fields += `{"id":"opt` + string(rune('a'+i)) + `","name":` + string(raw) + `}`
	}
	fields += `]}]}`
	if graphqlBody == "" {
		graphqlBody = `exec sh -c 'echo "no graphql in offline test" >&2; exit 1'`
	}
	script := `#!/bin/sh
echo "$*" >> '` + callsPath + `'
case "$1 $2" in
  "api graphql") ` + graphqlBody + ` ;;
  "project item-list") echo '` + items + `' ;;
  "project field-list") echo '` + fields + `' ;;
  "project item-edit"|"project item-add"|"issue edit"|"issue comment"|"issue close"|"issue create") exit 0 ;;
  *) echo "unexpected fake gh: $*" >&2; exit 2 ;;
esac
`
	gh := filepath.Join(dir, "gh")
	must(t, os.WriteFile(gh, []byte(script), 0o700)) // #nosec G306 -- private test fixture executable
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return callsPath
}

// githubDoctorConfig loads a github-project config with the given status
// names and a gate outside .beads, ready for checkTracker.
func githubDoctorConfig(t *testing.T, extraTracker string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	must(t, os.MkdirAll(filepath.Join(repo, "gates"), 0o750))
	must(t, os.WriteFile(filepath.Join(repo, "gates", "g.formula.toml"), []byte("[gate]\ntype = \"shell\"\ncommand = \"true\"\n"), 0o600))
	wf := filepath.Join(repo, "WORKFLOW.md")
	must(t, os.WriteFile(wf, []byte("---\n---\nWork {{ issue }}\n"), 0o600))
	cfgPath := filepath.Join(dir, "config.yaml")
	yaml := "harness: acp\nacp:\n  command: [\"sh\"]\nworkflow_path: " + wf +
		"\nworkflows:\n  - name: general\n    label: lambe:general\n    path: " + wf +
		"\n    gate_dir: " + filepath.Join(repo, "gates") +
		"\ntrackers:\n  - name: hq\n    type: github-project\n    path: " + repo +
		"\n    owner: andrew-bierman\n    project_number: 5\n    repo: andrew-bierman/lambe\n" + extraTracker
	must(t, os.WriteFile(cfgPath, []byte(yaml), 0o600))
	cfg, err := config.Load(config.Options{File: cfgPath, Env: []string{}})
	must(t, err)
	return cfg
}

func trackerStatusResult(t *testing.T, rs []checkResult) *checkResult {
	t.Helper()
	for i := range rs {
		if rs[i].Name == "tracker-status" {
			return &rs[i]
		}
	}
	return nil
}

// TestDoctorGitHubStatusNamesUseTrimmedCaseInsensitiveMatch drives
// checkTracker against a real board option list. Default "In Progress" and
// "In Review" work with "In progress" and "In review", so only the genuinely
// absent default is warned, with its Blocked fallback named.
func TestDoctorGitHubStatusNamesUseTrimmedCaseInsensitiveMatch(t *testing.T) {
	fakeDoctorGH(t, []string{"Backlog", "Ready", "Todo", "In progress", "In review", "Blocked", "Done"}, "")
	cfg := githubDoctorConfig(t, "")
	rs := checkTracker(context.Background(), cfg)
	warn := trackerStatusResult(t, rs)
	if warn == nil || warn.Status != statusWarn {
		t.Fatalf("checkTracker = %+v, want a tracker-status warning", rs)
	}
	if !strings.Contains(warn.Detail, `status_needs_human "Needs Human"`) || !strings.Contains(warn.Detail, `falls back to "Blocked"`) {
		t.Errorf("warning = %q, want the absent Needs Human and its Blocked fallback", warn.Detail)
	}
	for _, matched := range []string{"status_todo", "status_in_progress", "status_in_review", "status_done"} {
		if strings.Contains(warn.Detail, matched) {
			t.Errorf("warning names %s, which matches the board case-insensitively: %q", matched, warn.Detail)
		}
	}
}

func TestDoctorGitHubStatusNamesFlagRealMismatch(t *testing.T) {
	fakeDoctorGH(t, []string{"Todo", "Doing", "Review", "Done"}, "")
	cfg := githubDoctorConfig(t, "")
	cfg.Trackers[0].StatusInProgress = "Doing"
	cfg.Trackers[0].StatusInReview = "Review"
	cfg.Trackers[0].StatusNeedsHuman = "Needs Human"
	rs := checkTracker(context.Background(), cfg)
	warn := trackerStatusResult(t, rs)
	if warn == nil || warn.Status != statusWarn {
		t.Fatalf("checkTracker = %+v, want tracker-status warning for absent names", rs)
	}
	if !strings.Contains(warn.Detail, `status_needs_human "Needs Human"`) {
		t.Errorf("warning = %q, want absent needs-human", warn.Detail)
	}
	if strings.Contains(warn.Detail, "status_in_progress") || strings.Contains(warn.Detail, "status_in_review") || strings.Contains(warn.Detail, "status_todo") || strings.Contains(warn.Detail, "status_done") {
		t.Errorf("warning names configured board options as missing: %q", warn.Detail)
	}
	if strings.Contains(warn.Detail, "falls back") {
		t.Errorf("warning claims a fallback the board does not have: %q", warn.Detail)
	}
}

// TestDoctorGitHubProbeDeadline pins that checkTracker probes under the
// paged-read deadline and does not hang on a stalled board.
func TestDoctorGitHubProbeDeadline(t *testing.T) {
	old := githubDoctorTimeout
	defer func() { githubDoctorTimeout = old }()
	if old < 2*time.Minute {
		t.Fatalf("githubDoctorTimeout = %s, want at least 2m for a paged read", old)
	}
	githubDoctorTimeout = 150 * time.Millisecond
	fakeDoctorGH(t, []string{"Todo", "Done"}, "exec sleep 30")
	cfg := githubDoctorConfig(t, "")
	start := time.Now()
	rs := checkTracker(context.Background(), cfg)
	elapsed := time.Since(start)
	if elapsed > 3*time.Second {
		t.Fatalf("checkTracker took %s, want the short probe deadline enforced", elapsed)
	}
	if len(rs) == 0 || rs[0].Name != "tracker" || rs[0].Status != statusFail {
		t.Fatalf("checkTracker = %+v, want a failed tracker probe", rs)
	}
	if !strings.Contains(rs[0].Detail, "deadline") && !strings.Contains(rs[0].Detail, "context") {
		t.Errorf("failure = %q, want a timeout/cancellation from the probe deadline", rs[0].Detail)
	}
}
