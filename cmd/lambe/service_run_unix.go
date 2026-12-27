//go:build !windows

package main

import "context"

func runDaemonMaybeService(args []string, run func(context.Context, []string) error) error {
	ctx, stop := signalStopContext(context.Background())
	defer stop()
	return run(ctx, args)
}
