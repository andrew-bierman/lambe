package main

import (
	"os"
	"strings"
	"testing"

	"github.com/andrew-bierman/lambe/internal/symphony"
)

func TestSymphonyTrackerSecretMustBeSetAndNonBlank(t *testing.T) {
	const name = "LAMBE_TEST_SYMPHONY_TRACKER_CREDENTIAL"
	const value = "fixture-only-sensitive-value"
	dir := t.TempDir()
	wf, err := symphony.ParseWorkflow([]byte(`---
tracker:
  kind: command
  provider:
    command: [/bin/sh]
    secret_env: [LAMBE_TEST_SYMPHONY_TRACKER_CREDENTIAL]
  active_states: [Todo]
  terminal_states: [Done]
---
Work.`), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(name, value)
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
	if _, _, err := symphonySettings(wf, dir); err == nil || !strings.Contains(err.Error(), "unset or blank") {
		t.Fatalf("unset credential validation = %v", err)
	}
	t.Setenv(name, " \t ")
	if _, _, err := symphonySettings(wf, dir); err == nil || !strings.Contains(err.Error(), "unset or blank") {
		t.Fatalf("blank credential validation = %v", err)
	}
	t.Setenv(name, value)
	if reader, _, err := symphonySettings(wf, dir); reader == nil || err != nil {
		t.Fatal("configured credential did not pass validation")
	}
}
