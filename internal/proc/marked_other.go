// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !linux

package proc

import (
	"context"
	"time"
)

// TerminateMarkedGroup needs to read other processes' environments and to
// signal through process handles; this platform is not supported, so nothing
// is signaled.
func TerminateMarkedGroup(context.Context, int, string, string, time.Duration) error {
	return ErrGroupUnverified
}
