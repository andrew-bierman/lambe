//go:build !linux && !darwin && !freebsd && !windows

package main

import "errors"

// diskFreeSpace has no portable implementation here, so doctor reports the
// free space as unknown.
func diskFreeSpace(string) (free, total uint64, err error) {
	return 0, 0, errors.ErrUnsupported
}
