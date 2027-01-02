// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package proc

import (
	"strconv"
	"strings"
	"testing"
)

func TestParseProcStatHelpers(t *testing.T) {
	t.Parallel()

	// Build a valid 52-field /proc/<pid>/stat line whose comm contains spaces
	// and nested parentheses.
	fields := make([]string, 49)
	for i := range fields {
		fields[i] = strconv.Itoa(i + 100)
	}
	fields[0] = "S"
	fields[1] = "1"
	fields[2] = "4242"
	fields[19] = "987654321"
	fields[47] = "1000"
	fields[48] = "1064"
	line := []byte("4242 (cmd (with) parens) " + strings.Join(fields, " ") + "\n")

	if start, ok := parseProcStartTime(line); !ok || string(start) != "987654321" {
		t.Fatalf("parseProcStartTime = %q, %v; want 987654321, true", start, ok)
	}
	if pgid, zombie, ok := parseProcGroup(line); !ok || pgid != 4242 || zombie {
		t.Fatalf("parseProcGroup = (%d, %v, %v); want (4242, false, true)", pgid, zombie, ok)
	}
	pgid, zombie, envStart, envEnd, hasEnv, ok := parseProcGroupAndEnv(line)
	if !ok || !hasEnv || pgid != 4242 || zombie || envStart != 1000 || envEnd != 1064 {
		t.Fatalf("parseProcGroupAndEnv = (%d, %v, %d, %d, %v, %v)", pgid, zombie, envStart, envEnd, hasEnv, ok)
	}

	// Zombie state and short stat without env bounds.
	shortZombie := []byte("99 (sh) Z 1 99\n")
	if pgid, zombie, ok := parseProcGroup(shortZombie); !ok || pgid != 99 || !zombie {
		t.Fatalf("zombie parseProcGroup = (%d, %v, %v); want (99, true, true)", pgid, zombie, ok)
	}
	pgid, zombie, _, _, hasEnv, ok = parseProcGroupAndEnv(shortZombie)
	if !ok || hasEnv || pgid != 99 || !zombie {
		t.Fatalf("zombie parseProcGroupAndEnv = (%d, %v, %v, %v); want (99, true, false, true)", pgid, zombie, hasEnv, ok)
	}

	// Malformed line with no closing parenthesis.
	malformed := []byte("99 (unterminated S 1 99")
	if _, ok := parseProcStartTime(malformed); ok {
		t.Fatal("malformed stat returned a start time")
	}
	if _, _, ok := parseProcGroup(malformed); ok {
		t.Fatal("malformed stat returned a group")
	}
}

func TestHasEnvEntry(t *testing.T) {
	t.Parallel()
	want := []byte(AgentRunEnv + "=mine")
	tests := []struct {
		name    string
		environ []byte
		want    bool
	}{
		{"empty", nil, false},
		{"exact with trailing nul", []byte("PATH=/bin\x00" + AgentRunEnv + "=mine\x00HOME=/root\x00"), true},
		{"exact without trailing nul", []byte("PATH=/bin\x00" + AgentRunEnv + "=mine"), true},
		{"prefix mismatch", []byte(AgentRunEnv + "=mine-too\x00"), false},
		{"empty value", []byte(AgentRunEnv + "=\x00"), false},
		{"other var containing marker", []byte("OTHER=" + AgentRunEnv + "=mine\x00"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := hasEnvEntry(tc.environ, want); got != tc.want {
				t.Fatalf("hasEnvEntry(%q) = %v, want %v", tc.environ, got, tc.want)
			}
		})
	}
}
