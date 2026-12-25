package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/config"
)

// A dangling user config, such as a link into an unmounted dotfiles checkout,
// used to read as "no config", so lambe ran on its built-in defaults.
func TestCLIDanglingUserConfigIsAnError(t *testing.T) {
	dir := isolatedConfigDir(t)
	t.Setenv("LAMBE_CONFIG", "")
	t.Chdir(t.TempDir())
	if _, source, err := resolveConfigPath(""); err != nil || source != configFromNone {
		t.Fatalf("without a file: source %q, err %v", source, err)
	}
	must(t, os.MkdirAll(filepath.Join(dir, "lambe"), 0o750))
	must(t, os.Symlink(filepath.Join(dir, "gone.yaml"), config.DefaultPath()))
	if path, source, err := resolveConfigPath(""); err == nil {
		t.Fatalf("dangling link resolved to %q (%s)", path, source)
	}
}

// A project config in the home directory is never read, so init must not
// report success after writing one.
func TestCLIInitProjectRefusesHome(t *testing.T) {
	isolatedConfigDir(t)
	home := os.Getenv("HOME")
	t.Chdir(home)
	code, stdout, stderr := cliExecute("init", "--project", "--non-interactive")
	if code != exitUsage || !strings.Contains(stderr, "--global") {
		t.Errorf("code %d, stdout %q, stderr %q; want a usage error naming --global", code, stdout, stderr)
	}
	for _, name := range []string{config.ProjectConfigRel, "WORKFLOW.md"} {
		if _, err := os.Lstat(filepath.Join(home, name)); err == nil { // #nosec G703 -- below the test's own home
			t.Errorf("init wrote %s", name)
		}
	}
}

// cliExecute runs one command in this process with the environment as it is.
func cliExecute(args ...string) (code int, stdout, stderr string) {
	var out, errOut strings.Builder
	code = execute(args, strings.NewReader(""), &out, &errOut)
	return code, out.String(), errOut.String()
}
