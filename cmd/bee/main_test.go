package main

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/tokhive/bee/agent"
)

// bee run logs how it stopped, but another Bee holding the configuration is
// printed as it is, so install.sh can match its first line.
func TestRunPrintsAnotherBeeHoldingTheConfigurationPlainly(t *testing.T) {
	held := fmt.Errorf("%w\nguidance", bee.ErrAlreadyRunning)
	for _, tc := range []struct {
		args []string
		err  error
		logs bool
	}{
		{[]string{"run"}, errors.New("connection lost"), true},
		{[]string{"run"}, held, false},
		{[]string{"login"}, held, false},
		{[]string{"status"}, errors.New("not paired"), false},
		{nil, errors.New("x"), false},
	} {
		if got := logsError(tc.args, tc.err); got != tc.logs {
			t.Errorf("logsError(%q, %v) = %t", tc.args, tc.err, got)
		}
	}
}

// Ordinary commands inherit signal-driven cancellation from the process
// context. Re-arming the source for a later drain replaces the source's own
// subscription but must leave that context valid: once canceled it stays
// canceled, with the same Done channel and error.
func TestSignalContextStaysCanceledAcrossRearm(t *testing.T) {
	source := newSignalSource()
	defer source.Stop()
	ctx := bee.WithStopSignalSource(source.Context(), source)
	done := ctx.Done()
	if ctx.Err() != nil {
		t.Fatal("fresh signal context was cancelled")
	}
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	// Rearming unregisters and cancels the subscription it replaces, as the
	// first stop signal does.
	source.Rearm()
	select {
	case <-done:
	default:
		t.Fatal("signal context did not cancel when the source fired")
	}
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("ctx.Err() = %v, want context.Canceled", ctx.Err())
	}
	if ctx.Done() != done {
		t.Fatal("Rearm replaced the process context's Done channel")
	}
	source.Rearm()
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("ctx.Err() = %v after a second rearm, want context.Canceled", ctx.Err())
	}
	select {
	case <-child.Done():
	default:
		t.Fatal("derived child context was not canceled")
	}
	if !errors.Is(child.Err(), context.Canceled) {
		t.Fatalf("child.Err() = %v, want context.Canceled", child.Err())
	}
	// A later drain observes the replacement subscription through the source.
	next := source.Done()
	if next == done {
		t.Fatal("Rearm did not install a fresh signal subscription")
	}
}

func TestSignalSourceStaysStopped(t *testing.T) {
	source := newSignalSource()
	source.Stop()
	before := source.Done()
	source.Rearm()
	if source.Done() != before {
		t.Fatal("Rearm installed a signal subscription after Stop")
	}
}
