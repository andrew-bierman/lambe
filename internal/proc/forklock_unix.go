// SPDX-License-Identifier: GPL-3.0-or-later

//go:build unix

package proc

import "syscall"

// WithForkLock runs fn while holding syscall.ForkLock for reading so no
// concurrent fork can inherit an open write descriptor and trigger ETXTBSY
// when executing a freshly written file on Unix.
func WithForkLock(fn func()) {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	fn()
}
