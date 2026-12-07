package config

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestWakeCommandConfig(t *testing.T) {
	path := writeTemp(t, `wake_command: [./wake, "literal argument"]`)
	cfg, err := Load(Options{File: path, Env: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(filepath.Dir(path), "wake"), "literal argument"}
	if !slices.Equal(cfg.WakeCommand, want) {
		t.Fatalf("wake_command = %q, want %q", cfg.WakeCommand, want)
	}
	for _, invalid := range []string{`wake_command: []`, `wake_command: [123]`, `wake_command: wake`} {
		if _, err := Load(Options{File: writeTemp(t, invalid), Env: []string{}}); err == nil {
			t.Errorf("accepted invalid config %q", invalid)
		}
	}
}
