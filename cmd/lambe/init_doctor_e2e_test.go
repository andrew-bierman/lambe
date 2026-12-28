package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/gate"
)

func TestInitAndDoctorMissingTrackerE2E(t *testing.T) {
	t.Parallel()
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "lambe")
	build := exec.Command("go", "build", "-o", binPath, ".") // #nosec G204 -- fixed package build in test.
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	home := t.TempDir()
	repoDir := filepath.Join(home, "my project")
	if err := os.MkdirAll(repoDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", repoDir).CombinedOutput(); err != nil { // #nosec G204 -- fixed git init in t.TempDir.
		t.Fatalf("git init: %v\n%s", err, out)
	}

	// Build a PATH that has standard tools (including git) but no bd binary.
	noBDPath := pathWithout(t, "bd")
	env := []string{
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"PATH=" + noBDPath,
	}

	initCmd := exec.Command(binPath, "init", "--project", "--non-interactive", "--acp-command", `["sh"]`) // #nosec G204 -- test binary built above.
	initCmd.Dir = repoDir
	initCmd.Env = env
	initOut, err := initCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("lambe init failed: %v\n%s", err, initOut)
	}
	if _, statErr := os.Stat(filepath.Join(repoDir, ".beads")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf(".beads must not be created when no tracker exists, stat err = %v", statErr)
	}
	if strings.Contains(string(initOut), "re-run `lambe init`") {
		t.Fatalf("init output must not suggest re-running lambe init:\n%s", initOut)
	}
	gateLine := extractLineContaining(string(initOut), "gate.formula.toml")
	if gateLine == "" {
		t.Fatalf("init output missing runnable gate.formula.toml next step:\n%s", initOut)
	}

	doctorCmd := exec.Command(binPath, "doctor", "--json") // #nosec G204 -- test binary built above.
	doctorCmd.Dir = repoDir
	doctorCmd.Env = env
	doctorOut, doctorErr := doctorCmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(doctorErr, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("lambe doctor err = %v, want exit 1\n%s", doctorErr, doctorOut)
	}
	if status := doctorCheckStatus(t, doctorOut, "tracker"); status == statusOK {
		t.Fatalf("tracker status = %q, want non-ok before bd init\n%s", status, doctorOut)
	}

	if os.Getenv("LAMBE_TEST_BD") != "1" {
		return
	}
	bdPath, err := exec.LookPath("bd")
	if err != nil {
		t.Fatalf("LAMBE_TEST_BD=1 but bd not on PATH: %v", err)
	}
	bdInit := exec.Command(bdPath, "init", "--prefix", "smoke", "--non-interactive") // #nosec G204 -- resolved bd binary for E2E verification.
	bdInit.Dir = repoDir
	bdInit.Env = append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
	if out, err := bdInit.CombinedOutput(); err != nil {
		t.Fatalf("bd init: %v\n%s", err, out)
	}
	gateCmd := strings.TrimSpace(strings.SplitN(gateLine, "   #", 2)[0])
	if out, err := exec.Command("sh", "-c", gateCmd).CombinedOutput(); err != nil { // #nosec G204 -- literal next-step command printed by lambe init in t.TempDir.
		t.Fatalf("printed gate command %q failed: %v\n%s", gateCmd, err, out)
	}
	gatePath := filepath.Join(repoDir, ".beads", "formulas", "gate.formula.toml")
	spec, err := gate.ParseSpecFile(gatePath)
	if err != nil {
		t.Fatalf("ParseSpecFile(%s): %v", gatePath, err)
	}
	if gateOut, gateErr := exec.Command("sh", "-c", spec.Config.Command).CombinedOutput(); gateErr == nil { // #nosec G204 -- literal starter gate command from lambe init.
		t.Fatalf("starter gate command %q exited 0, want non-zero fail-closed exit:\n%s", spec.Config.Command, gateOut)
	}

	doctorAfterCmd := exec.Command(binPath, "doctor", "--json") // #nosec G204 -- test binary built above.
	doctorAfterCmd.Dir = repoDir
	doctorAfterCmd.Env = append(env, "PATH="+filepath.Dir(bdPath)+string(os.PathListSeparator)+noBDPath)
	doctorAfterOut, doctorAfterErr := doctorAfterCmd.CombinedOutput()
	if doctorAfterErr != nil {
		t.Fatalf("lambe doctor after following printed next steps failed: %v\n%s", doctorAfterErr, doctorAfterOut)
	}
	if status := doctorCheckStatus(t, doctorAfterOut, "tracker"); status != statusOK {
		t.Fatalf("tracker status = %q, want ok after bd init\n%s", status, doctorAfterOut)
	}
	if status := doctorCheckStatus(t, doctorAfterOut, "gates"); status != statusOK {
		t.Fatalf("gates status = %q, want ok after printed gate command\n%s", status, doctorAfterOut)
	}
}

func extractLineContaining(text, substr string) string {
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, substr) {
			return line
		}
	}
	return ""
}

func pathWithout(t *testing.T, exe string) string {
	t.Helper()
	var kept []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, exe)); err == nil { // #nosec G703 -- test PATH filtering on fixed executable name.
			continue
		}
		kept = append(kept, dir)
	}
	return strings.Join(kept, string(os.PathListSeparator))
}

func doctorCheckStatus(t *testing.T, raw []byte, name string) string {
	t.Helper()
	var results []checkResult
	if err := json.Unmarshal(raw, &results); err != nil {
		t.Fatalf("unmarshal doctor json: %v\n%s", err, raw)
	}
	for _, r := range results {
		if r.Name == name {
			return r.Status
		}
	}
	t.Fatalf("missing %q check in %s", name, raw)
	return ""
}
