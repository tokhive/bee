package main

import (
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
