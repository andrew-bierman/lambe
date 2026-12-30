//go:build linux || darwin || freebsd

package main

import "golang.org/x/sys/unix"

// diskFreeSpace returns the bytes an unprivileged process may still write to
// the filesystem holding path, and that filesystem's size.
func diskFreeSpace(path string) (free, total uint64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	block := uint64(st.Bsize) // #nosec G115 -- a block size is positive
	// FreeBSD counts available blocks below zero once only the superuser
	// reserve is left.
	if int64(st.Bavail) > 0 { // #nosec G115 -- block counts fit in 63 bits
		free = uint64(st.Bavail) * block // #nosec G115 -- checked to be positive
	}
	return free, st.Blocks * block, nil
}
