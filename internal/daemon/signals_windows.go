//go:build !unix

package daemon

import (
	"os"
	"os/signal"
	"syscall"
)

func notifyLifecycleSignals(ch chan<- os.Signal) {
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
}

func notifyStopSignals(ch chan<- os.Signal) {
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
}

func notifyReloadSignals(_ chan<- os.Signal) {}

func isReloadSignal(_ os.Signal) bool {
	return false
}
