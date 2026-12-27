//go:build unix

package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// ignoreBrokenPipe installs a SIGPIPE handler so losing a log reader does not
// terminate the daemon and orphan supervised agents.
func ignoreBrokenPipe() {
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
}

func signalStopContext(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, syscall.SIGTERM, syscall.SIGINT)
}
