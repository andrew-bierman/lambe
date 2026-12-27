//go:build windows

package main

import (
	"context"
	"errors"
	"sync"
	"time"

	kservice "github.com/kardianos/service"

	"github.com/andrew-bierman/lambe/internal/daemon"
)

type windowsDaemonProgram struct {
	args   []string
	run    func(context.Context, []string) error
	cancel context.CancelFunc
	done   chan struct{}

	mu     sync.Mutex
	runErr error
	logger kservice.Logger
}

func (p *windowsDaemonProgram) Start(s kservice.Service) error {
	if l, err := s.Logger(nil); err == nil {
		p.logger = l
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.done = make(chan struct{})
	go func() {
		defer close(p.done)
		err := p.run(ctx, p.args)
		p.mu.Lock()
		p.runErr = err
		p.mu.Unlock()
		if err != nil && p.logger != nil {
			_ = p.logger.Error(err)
		}
		if ctx.Err() == nil {
			// The daemon exited on its own; ask SCM to stop so Execute returns
			// and applies the configured recovery policy when appropriate.
			go func() { _ = s.Stop() }()
		}
	}()
	return nil
}

func (p *windowsDaemonProgram) Stop(_ kservice.Service) error {
	if p.cancel != nil {
		p.cancel()
	}
	if p.done != nil {
		select {
		case <-p.done:
		case <-time.After(daemon.ShutdownBound + 5*time.Second):
		}
	}
	p.mu.Lock()
	err := p.runErr
	p.mu.Unlock()
	if errors.Is(err, daemon.ErrLockHeld) {
		// Another instance already owns the lock; stop cleanly rather than
		// triggering SCM's failure restart loop.
		return nil
	}
	return err
}

func runDaemonMaybeService(args []string, run func(context.Context, []string) error) error {
	if kservice.Interactive() {
		ctx, stop := signalStopContext(context.Background())
		defer stop()
		return run(ctx, args)
	}
	prg := &windowsDaemonProgram{args: args, run: run}
	svc, err := kservice.New(prg, &kservice.Config{Name: windowsServiceName})
	if err != nil {
		return err
	}
	svcErr := svc.Run()
	prg.mu.Lock()
	runErr := prg.runErr
	prg.mu.Unlock()
	if runErr != nil {
		return runErr
	}
	return svcErr
}
