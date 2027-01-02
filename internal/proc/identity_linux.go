// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package proc

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
)

// cachedBootID stores /proc/sys/kernel/random/boot_id after the first
// successful non-empty read; the kernel boot UUID is immutable for this boot.
var cachedBootID atomic.Pointer[string]

// linuxBootID returns the kernel's per-boot UUID, caching the first successful
// read for the lifetime of the process.
func linuxBootID() (string, error) {
	if p := cachedBootID.Load(); p != nil {
		return *p, nil
	}
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", fmt.Errorf("read boot identity: %w", err)
	}
	id := strings.TrimSpace(string(raw))
	if id == "" {
		return "", fmt.Errorf("read boot identity: empty boot_id")
	}
	cachedBootID.Store(&id)
	return id, nil
}

// readProcStatFile reads /proc/<pid>/stat into buf when it fits (typical lines
// are ~150-300 bytes) and falls back to os.ReadFile for longer lines.
func readProcStatFile(pid int, buf []byte) ([]byte, error) {
	path := "/proc/" + strconv.Itoa(pid) + "/stat"
	f, err := os.Open(path) // #nosec G304 -- /proc/<pid>/stat from validated integer pid
	if err != nil {
		return nil, err
	}
	n, readErr := io.ReadFull(f, buf)
	_ = f.Close()
	if readErr == nil {
		// buf filled completely; fall back so a long line is never truncated.
		return os.ReadFile(path) // #nosec G304 -- /proc/<pid>/stat from validated integer pid
	}
	if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
		return buf[:n], nil
	}
	return nil, readErr
}

func isStatSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

func nextStatField(b []byte) (field, rest []byte) {
	i := 0
	for i < len(b) && isStatSpace(b[i]) {
		i++
	}
	start := i
	for i < len(b) && !isStatSpace(b[i]) {
		i++
	}
	return b[start:i], b[i:]
}

// parseProcStartTime extracts field 22 (zero-based index 19 after comm's
// closing ')') from /proc/<pid>/stat without allocating a slice of all fields.
func parseProcStartTime(data []byte) ([]byte, bool) {
	const startTimeFieldIndex = 19
	split := bytes.LastIndexByte(data, ')')
	if split < 0 {
		return nil, false
	}
	rest := data[split+1:]
	for idx := 0; ; idx++ {
		var field []byte
		field, rest = nextStatField(rest)
		if len(field) == 0 {
			return nil, false
		}
		if idx == startTimeFieldIndex {
			return field, true
		}
	}
}

// ProcessIdentity identifies this incarnation of a process, rather than its recyclable pid.
func ProcessIdentity(pid int) (string, error) {
	if pid <= 1 {
		return "", fmt.Errorf("invalid agent pid %d", pid)
	}
	var buf [512]byte
	data, err := readProcStatFile(pid, buf[:])
	if err != nil {
		return "", err
	}
	if bytes.LastIndexByte(data, ')') < 0 {
		return "", fmt.Errorf("malformed process stat for %d", pid)
	}
	startField, ok := parseProcStartTime(data)
	if !ok {
		return "", fmt.Errorf("missing process start time for %d", pid)
	}
	start, err := strconv.ParseUint(string(startField), 10, 64)
	if err != nil || start == 0 {
		return "", fmt.Errorf("invalid process start time for %d", pid)
	}
	boot, err := linuxBootID()
	if err != nil {
		return "", err
	}
	return "linux:" + boot + ":" + string(startField), nil
}
