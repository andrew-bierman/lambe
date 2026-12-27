// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !unix

package proc

// WithForkLock runs fn directly on non-Unix platforms that do not have POSIX
// fork/ETXTBSY semantics.
func WithForkLock(fn func()) {
	fn()
}
