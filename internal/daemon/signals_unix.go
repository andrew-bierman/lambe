//go:build unix

package daemon

import (
	"os"
	"os/signal"
	"syscall"
)

func notifyLifecycleSignals(ch chan<- os.Signal) {
	signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
}

func notifyStopSignals(ch chan<- os.Signal) {
	signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
}

func notifyReloadSignals(ch chan<- os.Signal) {
	signal.Notify(ch, syscall.SIGHUP)
}

func isReloadSignal(s os.Signal) bool {
	return s == syscall.SIGHUP
}
