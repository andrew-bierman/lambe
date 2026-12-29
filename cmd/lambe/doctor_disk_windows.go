//go:build windows

package main

import "golang.org/x/sys/windows"

// diskFreeSpace returns the bytes this user may still write to the volume
// holding path, and that volume's size.
func diskFreeSpace(path string) (free, total uint64, err error) {
	dir, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, err
	}
	if err := windows.GetDiskFreeSpaceEx(dir, &free, &total, nil); err != nil {
		return 0, 0, err
	}
	return free, total, nil
}
