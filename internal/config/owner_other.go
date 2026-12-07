//go:build !unix

package config

import "os"

// shortcut: no owner check off unix (lambe is unix-only), add one if that changes.
func ownedAndPrivate(fi os.FileInfo) bool { return fi.Mode().Perm()&0o022 == 0 }
