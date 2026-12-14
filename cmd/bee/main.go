package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/tokhive/bee/agent"
)

// version is set by release builds: -ldflags "-X main.version=v1.2.3".
var version string

// defaultHive is set by builds for another Hive: -ldflags "-X main.defaultHive=https://hive.example".
var defaultHive string

func main() {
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
	ctx, cancel := signal.NotifyContext(context.Background(), stopSignals...)
	defer cancel()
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
