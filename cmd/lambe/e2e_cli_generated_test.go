package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Rex runs Lua 5.1, whose strings know no \u, \x or \U escape: a path with a
// character Go considers unprintable made the generated file a syntax error.
func TestCLISetupRexWritesLuaStrings(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"/home/ü/rex", `"/home/ü/rex"`},
		{"/a\u3000b\u200dc", "\"/a\u3000b\u200dc\""},
		{`/q"b\s`, `"/q\"b\\s"`},
		{"/n\n1\x01\x7f", `"/n\0101\001\127"`},
	} {
		if got := luaString(tc.in); got != tc.want {
			t.Errorf("luaString(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
	dir := filepath.Join(t.TempDir(), "rex\u3000dir")
	body, err := rexShimBody(dir)
	must(t, err)
	for name, text := range map[string]string{"lambe.lua": string(body), "init.lua": rexInitBlock(dir, nil)} {
		if strings.Contains(text, `\u3000`) || !strings.Contains(text, dir) {
			t.Errorf("%s does not carry the directory verbatim:\n%s", name, text)
		}
	}
}

// overrides.yaml is found through XDG_CONFIG_HOME, which a systemd user manager
// does not inherit from a shell profile.
func TestCLIServiceUnitKeepsConfigHome(t *testing.T) {
	sys := (&fakeSys{}).env("linux", t.TempDir())
	cfg := writeConfig(t)
	render := func(args ...string) string {
		t.Helper()
		var out strings.Builder
		must(t, runService(append([]string{"install", "--dry-run", "--config", cfg}, args...), sys, &out))
		return out.String()
	}
	custom := filepath.Join(t.TempDir(), "my config")
	t.Setenv("XDG_CONFIG_HOME", custom)
	if unit := render(); !strings.Contains(unit, `Environment="XDG_CONFIG_HOME=`+custom+`"`) {
		t.Errorf("unit lacks XDG_CONFIG_HOME:\n%s", unit)
	}
	if unit := render("--manager", "launchd"); strings.Contains(unit, "XDG_CONFIG_HOME") {
		t.Errorf("macOS ignores XDG_CONFIG_HOME, but the plist sets it:\n%s", unit)
	}
	for _, usual := range []string{"", filepath.Join(sys.Home, ".config")} {
		t.Setenv("XDG_CONFIG_HOME", usual)
		if unit := render(); strings.Contains(unit, "XDG_CONFIG_HOME") {
			t.Errorf("XDG_CONFIG_HOME=%q needs no entry:\n%s", usual, unit)
		}
	}
}

// The script is run by bash itself, as pressing Tab would.
func TestCLIBashCompletionCompletes(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}
	_, script, _ := cliExecute("completion", "bash")
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "my config.yaml"), nil, 0o600))
	// `lambe help` lists the commands for the script.
	script = "lambe() { printf 'commands:\\n  service x\\n  setup x\\n\\n'; }\n" + script + `
COMP_WORDS=("$@"); COMP_CWORD=$(($# - 1)); _lambe
for word in "${COMPREPLY[@]}"; do printf '%s\n' "$word"; done
`
	for _, tc := range []struct {
		words []string
		want  string
	}{
		{[]string{"service", ""}, "install render validate status uninstall"},
		{[]string{"service", "in"}, "install"},
		{[]string{"config", "pa"}, "path"},
		{[]string{"service", "install", "--dr"}, "--dry-run"},
		{[]string{"claims", "release", "x-1", "--fo"}, "--force"},
		{[]string{"run", "WORKFLOW.md", "--symp"}, "--symphony"},
		{[]string{"help", "serv"}, "service"},
		{[]string{"run", "--config", "my"}, "my config.yaml"},
	} {
		cmd := exec.CommandContext(t.Context(), bash, append([]string{"--norc", "-c", script, "bash", "lambe"}, tc.words...)...) // #nosec G204 -- the generated script under test
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		got := strings.Split(strings.TrimSpace(string(out)), "\n")
		want := strings.Fields(tc.want)
		if slices.Contains(tc.words, "--config") {
			want = []string{tc.want} // one word with a space
		}
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("lambe %q completes to %q (%v), want %q", tc.words, got, err, want)
		}
	}
}

// TestCLIZshCompletesHelpTopics checks the generated script's text, because CI
// has no zsh to run it in.
func TestCLIZshCompletesHelpTopics(t *testing.T) {
	t.Parallel()
	script, err := completionScript("zsh")
	must(t, err)
	_, page, _ := strings.Cut(script, "    \"help\")\n")
	if action, _, _ := strings.Cut(page, ";;"); !strings.Contains(action, "_describe -t commands 'lambe command' commands") {
		t.Errorf("lambe help completes with %q, want the command list", action)
	}
}
