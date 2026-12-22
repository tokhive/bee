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
// context, even though the same source can be re-armed for drainable runs.
func TestSignalContextCancelsUntilRearmed(t *testing.T) {
	source := newSignalSource()
	defer source.Stop()
	ctx := bee.WithStopSignalSource(signalContext{Context: context.Background(), source: source}, source)
	done := ctx.Done()
	if ctx.Err() != nil {
		t.Fatal("fresh signal context was cancelled")
	}
	source.Rearm()
	select {
	case <-done:
	default:
		t.Fatal("signal context did not cancel when the source fired")
	}
	next := bee.WithStopSignalSource(signalContext{Context: context.Background(), source: source}, source)
	if next.Err() != nil {
		t.Fatal("rearmed signal context started cancelled")
	}
}
