// SPDX-License-Identifier: GPL-3.0-or-later

//go:build windows

package proc

import (
	"errors"
	"fmt"
	"math"
	"os"

	"golang.org/x/sys/windows"
)

// ProcessIdentity identifies this incarnation of a process using its Windows
// creation FILETIME (100-nanosecond resolution), rather than its recyclable pid.
func ProcessIdentity(pid int) (string, error) {
	if pid <= 0 || pid > math.MaxUint32 {
		return "", fmt.Errorf("invalid agent pid %d", pid)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid)) // #nosec G115 -- bounded above
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return "", fmt.Errorf("process %d: %w", pid, os.ErrNotExist)
		}
		return "", err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return "", err
	}
	if code != stillActive {
		return "", fmt.Errorf("process %d exited: %w", pid, os.ErrNotExist)
	}
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return "", err
	}
	if creation.HighDateTime == 0 && creation.LowDateTime == 0 {
		return "", fmt.Errorf("process %d creation time unavailable", pid)
	}
	return fmt.Sprintf("windows:%d:%d", creation.HighDateTime, creation.LowDateTime), nil
}
