//go:build !unix

package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

func ignoreBrokenPipe() {}

func signalStopContext(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
}
