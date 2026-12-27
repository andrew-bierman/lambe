//go:build !unix && !windows

package config

import "os"

func ownedAndPrivate(_ string, fi os.FileInfo) bool { return fi.Mode().Perm()&0o022 == 0 }
