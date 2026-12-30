package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/tokhive/bee/agent"
)

// signalSource owns the process's stop signals and can re-arm them after a
// user cancels a signal-triggered drain.
type signalSource struct {
	signals []os.Signal
	mu      sync.Mutex
	initial context.Context
	ctx     context.Context
	cancel  context.CancelFunc
	stopped bool
}

func newSignalSource(signals ...os.Signal) *signalSource {
	s := &signalSource{signals: signals}
	s.ctx, s.cancel = signal.NotifyContext(context.Background(), signals...)
	s.initial = s.ctx
	return s
}

// Context is the process context ordinary commands run under. It cancels on
// the first stop signal and never changes again; only a drainable session
// follows replacement subscriptions through Done and Rearm.
func (s *signalSource) Context() context.Context {
	return s.initial
}

func (s *signalSource) Done() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ctx.Done()
}

func (s *signalSource) Rearm() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	oldStop := s.cancel
	s.ctx, s.cancel = signal.NotifyContext(context.Background(), s.signals...)
	// Register the replacement before unregistering the old handler: a
	// signal in the gap must still be caught, not terminate Bee.
	if oldStop != nil {
		oldStop()
	}
}

func (s *signalSource) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	if s.cancel != nil {
		s.cancel()
	}
}

// version is set by release builds: -ldflags "-X main.version=v1.2.3".
var version string

// defaultHive is set by builds for another Hive: -ldflags "-X main.defaultHive=https://hive.example".
var defaultHive string

func main() {
	if err := bee.HardenProcess(); err != nil {
		// A restricted host may refuse prctl. Keep serving rather than
		// turning a defence-in-depth failure into a Bee outage.
		slog.Warn("process hardening unavailable", "error", err.Error())
	}
	if version != "" {
		bee.Version = version
	}
	if defaultHive != "" {
		bee.DefaultHive = defaultHive
	}
	stopSignals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	// A hangup of the terminal stops Bee the same way, so what it runs in
	// sessions of its own (agy) is ended too. Under nohup it stays ignored.
	if !signal.Ignored(syscall.SIGHUP) {
		stopSignals = append(stopSignals, syscall.SIGHUP)
	}
	source := newSignalSource(stopSignals...)
	defer source.Stop()
	ctx := bee.WithStopSignalSource(source.Context(), source)
	if err := runCommand(ctx, os.Args[1:]); err != nil && !(ctx.Err() != nil && errors.Is(err, ctx.Err())) {
		if errors.Is(err, bee.ErrInstallHandoffCancelled) {
			os.Exit(3)
		}
		if errors.Is(err, bee.ErrUpdateAvailable) {
			// bee update --check has already said which release is newer.
			os.Exit(10)
		}
		if logsError(os.Args[1:], err) {
			if code, summary, fix, ok := bee.Coded(err); ok {
				slog.Error("bee stopped", "code", code, "error", summary, "fix", fix)
			} else {
				slog.Error("bee stopped", "error", err.Error())
			}
		} else {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(1)
	}
}

// logsError says whether err ends the command as a log line rather than a
// bare message. The long-running bee run ends on a line shaped like the rest
// of its log, except when it never started because another Bee holds the
// configuration: that message is matched line by line, as one-shot commands
// print theirs.
func logsError(args []string, err error) bool {
	return len(args) > 0 && args[0] == "run" && !errors.Is(err, bee.ErrAlreadyRunning)
}

func runCommand(ctx context.Context, args []string) error {
	return bee.Run(ctx, args, os.Stdout)
}
