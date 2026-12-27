//go:build unix

package config

import (
	"os"
	"syscall"
)

// ownedAndPrivate: owned by the current user and not group/world-writable.
func ownedAndPrivate(_ string, fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid() && fi.Mode().Perm()&0o022 == 0
}
