package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// auditCLI runs the real binary with a private home directory.
type auditCLI struct {
	bin, home, dir string
	env            []string
}

func newAuditCLI(t *testing.T) *auditCLI {
	t.Helper()
	buildBinaries(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	return &auditCLI{bin: lambeBin, home: home, dir: home}
}

func (c *auditCLI) command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...) // #nosec G204 -- binaries and scripts under test.
	cmd.Dir = c.dir
	cmd.Env = append([]string{
		"HOME=" + c.home, "XDG_CONFIG_HOME=" + filepath.Join(c.home, ".config"),
		"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(),
	}, c.env...)
	return cmd
}

// run returns what lambe printed on each stream and its exit code. A command
// that outlives the generous bound fails the test.
func (c *auditCLI) run(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := c.command(ctx, c.bin, args...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("lambe %v did not finish: %v", args, ctx.Err())
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("lambe %v: %v", args, err)
	}
	return out.String(), errOut.String(), cmd.ProcessState.ExitCode()
}

func (c *auditCLI) write(t *testing.T, path, body string, mode os.FileMode) string {
	t.Helper()
	if !filepath.IsAbs(path) {
		path = filepath.Join(c.home, path)
	}
	must(t, os.MkdirAll(filepath.Dir(path), 0o750))
	must(t, os.WriteFile(path, []byte(body), mode)) // #nosec G703 -- path below the test's own home.
	return path
}

// A wrapper script (a version-manager shim) leaves the real program holding
// the output pipe when the wrapper is killed at its deadline. doctor used to
// wait for that program however long it ran.
func TestAuditCLIDoctorSurvivesHungWrappers(t *testing.T) {
	t.Parallel()
	c := newAuditCLI(t)
	running := c.write(t, "running", "", 0o600)
	// Runs before TempDir cleanup, so no wrapper outlives the test for long.
	t.Cleanup(func() { _ = os.Remove(running) })
	wrapper := fmt.Sprintf("#!/bin/sh\n(while [ -e '%s' ]; do sleep 1; done)\nexit 0\n", running)
	for _, name := range []string{"rex", "bd"} {
		c.write(t, filepath.Join("bin", name), wrapper, 0o700)
	}
	c.env = []string{"PATH=" + filepath.Join(c.home, "bin") + ":/usr/bin:/bin"}
	cfg := c.write(t, "c.yaml", fmt.Sprintf("trackers:\n  - {name: a, type: repo, path: %q}\n", c.home), 0o600)

	out, _, code := c.run(t, "doctor", "--json", "--config", cfg)
	var results []checkResult
	if err := json.Unmarshal([]byte(out), &results); err != nil || code != exitFailure {
		t.Fatalf("exit %d, decode: %v\n%s", code, err, out)
	}
	status := map[string]string{}
	for _, r := range results {
		status[r.Name] = r.Status
	}
	if status["bd"] != statusFail || status["rex"] != statusSkip {
		t.Errorf("bd = %q, rex = %q; want fail and skip", status["bd"], status["rex"])
	}
}

// The installed unit must name the same files the installing shell used, for
// paths systemd would otherwise expand and for a relative state directory.
func TestAuditCLIServiceUnitKeepsOddPaths(t *testing.T) {
	t.Parallel()
	c := newAuditCLI(t)
	odd := filepath.Join(c.home, "we ird $HOME 100%h")
	binary, err := os.ReadFile(c.bin)
	must(t, err)
	c.bin = c.write(t, filepath.Join(odd, "lambe"), string(binary), 0o700)
	cfg := c.write(t, filepath.Join(odd, "c.yaml"), "harness: pi\n", 0o600)
	c.env = []string{"LAMBE_STATE_DIR=state $x"}
	extra := filepath.Join(odd, "tools")

	out, errOut, code := c.run(t, "service", "install", "--manager", "systemd", "--root", c.home, "--config", cfg, "--path", extra)
	if code != exitOK {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	path := filepath.Join(c.home, ".config", "systemd", "user", systemdUnit)
	data, err := os.ReadFile(path) // #nosec G304 -- written by the command above.
	must(t, err)
	unit := string(data)
	gotConfig, gotPath := parseUnit(unit)
	if gotConfig != cfg || !strings.HasSuffix(gotPath, extra) {
		t.Errorf("doctor would read config %q and PATH %q", gotConfig, gotPath)
	}
	// systemd.exec(5): "$" has no special meaning in Environment=.
	if want := `Environment="LAMBE_STATE_DIR=` + filepath.Join(c.home, "state $x") + `"`; !strings.Contains(unit, want) {
		t.Errorf("unit lacks %s:\n%s", want, unit)
	}
	if want := `run --config "` + strings.NewReplacer("%", "%%", "$", "$$").Replace(cfg) + `"`; !strings.Contains(unit, want) {
		t.Errorf("unit lacks %s:\n%s", want, unit)
	}
	if _, err := exec.LookPath("systemd-analyze"); err != nil {
		t.Skip("systemd-analyze is not installed; the unit was checked as text only")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	// Other findings depend on the host's own units, so only this one counts.
	verified, _ := c.command(ctx, "systemd-analyze", "verify", "--user", path).CombinedOutput()
	if strings.Contains(string(verified), "is not executable") {
		t.Errorf("systemd cannot find the binary: %s", verified)
	}
}

// init.lua is often a link into a dotfiles repository, and the Rex server
// loads the shim from its own working directory.
func TestAuditCLISetupRexLinkedInitAndRelativeDir(t *testing.T) {
	t.Parallel()
	c := newAuditCLI(t)
	c.env = []string{"PATH=/usr/bin:/bin"} // no rex: init.lua is written unverified
	initLua := c.write(t, "dotfiles/init.lua", "-- mine\n", 0o600)
	link := filepath.Join(c.home, "rex", "init.lua")
	must(t, os.MkdirAll(filepath.Dir(link), 0o750))
	must(t, os.Symlink(initLua, link))
	body := func(path string) string {
		data, err := os.ReadFile(path) // #nosec G304 -- file in the test's home.
		must(t, err)
		return string(data)
	}
	check := func(step string, wantBlock bool) {
		t.Helper()
		if target, err := os.Readlink(link); err != nil || target != initLua {
			t.Fatalf("%s replaced the init.lua link: %q %v", step, target, err)
		}
		if got := body(initLua); !strings.HasPrefix(got, "-- mine\n") || strings.Contains(got, rexInitEnd) != wantBlock {
			t.Fatalf("%s left init.lua as:\n%s", step, got)
		}
	}
	if out, errOut, code := c.run(t, "setup", "rex", "--apply", "--dir", "rex"); code != exitOK {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	check("setup", true)
	dir := filepath.Join(c.home, "rex")
	if want := "local DIR = " + luaString(dir); !strings.Contains(body(filepath.Join(dir, rexShimName)), want) {
		t.Errorf("shim lacks %s", want)
	}
	if want := "dofile(" + luaString(filepath.Join(dir, rexShimName)) + ")"; !strings.Contains(body(initLua), want) {
		t.Errorf("init.lua lacks %s:\n%s", want, body(initLua))
	}
	if out, errOut, code := c.run(t, "setup", "rex", "--uninstall", "--apply", "--dir", "rex"); code != exitOK {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	check("uninstall", false)
}

// A script reading stdout gets JSON or nothing; errors go to stderr with the
// documented exit code.
func TestAuditCLIErrorsKeepStdoutClean(t *testing.T) {
	t.Parallel()
	c := newAuditCLI(t)
	bad := c.write(t, "bad.yaml", "supervisor:\n  tick_seconds: soon\n", 0o600)
	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"status", "--json", "--config", bad}, exitFailure},
		{[]string{"logs", "--json", "--config", bad}, exitFailure},
		{[]string{"enqueue", "--json", "--workflow", "w", "--config", bad, "id-1"}, exitFailure},
		{[]string{"global", "--json", "--all-hosts", "--config", bad}, exitFailure},
		{[]string{"doctor", "--json", "--config", bad}, exitFailure},
		{[]string{"config", "path", "--json", "--global", "--project"}, exitUsage},
		{[]string{"status", "--json", "--store", "nope"}, exitUsage},
		{[]string{"state-dir", "--json", "extra"}, exitUsage},
		{[]string{"service", "status", "--manager", "upstart"}, exitUsage},
	} {
		out, errOut, code := c.run(t, tc.args...)
		if code != tc.code {
			t.Errorf("%v: exit %d, want %d: %s", tc.args, code, tc.code, errOut)
		}
		if out != "" && !json.Valid([]byte(out)) {
			t.Errorf("%v: stdout is not JSON: %q", tc.args, out)
		}
		if out == "" && !strings.HasPrefix(errOut, "lambe: ") {
			t.Errorf("%v: no explanation on stderr: %q", tc.args, errOut)
		}
	}
}

// A failed install leaves the working binary and no debris behind.
func TestAuditCLIInstallScriptFailuresKeepTheOldBinary(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"curl", "tar"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "install.sh"))
	must(t, err)
	archive := buildTestTarGz(t, "lambe", "#!/bin/sh\necho new\n")
	name := fmt.Sprintf("lambe_1.2.3_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	for _, tc := range []struct {
		name, checksum, want string
		archive              []byte
		blocked              bool // a directory occupies the binary's path
	}{
		{name: "tampered archive", archive: append([]byte("x"), archive...), checksum: fmt.Sprintf("%x  %s\n", sha256.Sum256(archive), name), want: "FAILED"},
		{name: "archive missing from checksums", archive: archive, checksum: "00  other.tar.gz\n"},
		{name: "missing release", want: "404"},
		{name: "directory in the way", archive: archive, checksum: fmt.Sprintf("%x  %s\n", sha256.Sum256(archive), name), want: "is a directory", blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case tc.archive != nil && strings.HasSuffix(r.URL.Path, "/v1.2.3/"+name):
					_, _ = w.Write(tc.archive)
				case tc.archive != nil && strings.HasSuffix(r.URL.Path, "/v1.2.3/checksums.txt"):
					_, _ = w.Write([]byte(tc.checksum))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			home := t.TempDir()
			c := &auditCLI{home: home, dir: home, env: []string{
				"LAMBE_VERSION=1.2.3", "LAMBE_RELEASES_URL=" + srv.URL, "TMPDIR=" + t.TempDir(),
				"LAMBE_INSTALL_DIR=" + filepath.Join(home, "my bin"),
			}}
			installed := filepath.Join(home, "my bin", "lambe")
			if tc.blocked {
				must(t, os.MkdirAll(installed, 0o750))
			} else {
				c.write(t, installed, "old", 0o700)
			}
			out, err := c.command(t.Context(), "sh", script).CombinedOutput()
			if err == nil || !strings.Contains(string(out), tc.want) {
				t.Fatalf("err = %v, want a failure mentioning %q:\n%s", err, tc.want, out)
			}
			entries, err := os.ReadDir(filepath.Dir(installed))
			if err != nil || len(entries) != 1 {
				t.Errorf("install directory holds %v (%v), want only lambe", entries, err)
			}
			if tc.blocked {
				if inside, err := os.ReadDir(installed); err != nil || len(inside) != 0 {
					t.Errorf("wrote %v into the directory (%v)", inside, err)
				}
			} else if data, err := os.ReadFile(installed); err != nil || string(data) != "old" { // #nosec G304 -- file in the test's home.
				t.Errorf("old binary is now %q (%v)", data, err)
			}
		})
	}
}
