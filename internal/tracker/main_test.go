package tracker

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// realBD is the bd binary behind the hermetic wrapper, for the one test that
// must see bd's own directory search.
var realBD string

// TestMain keeps every test away from real trackers. bd honors an exported
// BEADS_DIR (or BEADS_DB) and otherwise searches parent directories, so a developer shell
// with one set, or a TMPDIR below a directory holding .beads (such as
// $HOME), would point throwaway tests at live data. The variables are dropped,
// and bd runs through a wrapper that binds it to its working directory.
func TestMain(m *testing.M) {
	os.Exit(runHermetic(m))
}

func runHermetic(m *testing.M) int {
	for _, name := range []string{"BEADS_DIR", "BEADS_DB"} {
		if err := os.Unsetenv(name); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	realBD = bdBin()
	if realBD == "" {
		return m.Run()
	}
	dir, err := os.MkdirTemp("", "hermetic-bd-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()
	quoted := "'" + strings.ReplaceAll(realBD, "'", `'\''`) + "'"
	script := "#!/bin/sh\n: \"${BEADS_DIR:=$(pwd -P)/.beads}\"\nexport BEADS_DIR\nexec " + quoted + " \"$@\"\n"
	wrapper := filepath.Join(dir, "bd")
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil { // #nosec G306 -- private executable test fixture.
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := os.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := os.Setenv("LAMBE_TEST_BD", "1"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}
