//go:build unix

package bee

import (
	"bufio"
	"context"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestWithoutTerminalStartsOwnSession checks that agy would lead a session
// of its own, which is what leaves it without a controlling terminal. A
// session leader also leads its own process group, which ps reports
// everywhere.
func TestWithoutTerminalStartsOwnSession(t *testing.T) {
	out, err := withoutTerminal(exec.Command("sh", "-c", `echo $$ $(ps -o pgid= -p $$)`)).Output()
	if err != nil {
		t.Skipf("ps not usable here: %v", err)
	}
	fields := strings.Fields(string(out))
	if len(fields) != 2 {
		t.Fatalf("unexpected output %q", out)
	}
	if fields[0] != fields[1] {
		t.Fatalf("process %s is in process group %s, want to lead a session of its own", fields[0], fields[1])
	}
}

// TestWithoutTerminalCancelEndsDescendants checks that cancelling agy also
// ends what it started, which no longer gets the terminal's Ctrl-C.
func TestWithoutTerminalCancelEndsDescendants(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	command := withoutTerminal(exec.CommandContext(ctx, "sh", "-c", `sleep 60 & echo $!; wait`))
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("unexpected output %q", line)
	}
	cancel()
	_ = command.Wait()
	deadline := time.Now().Add(5 * time.Second)
	for !errors.Is(syscall.Kill(child, 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(child, syscall.SIGKILL)
			t.Fatalf("process %d agy started is still running after cancel", child)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
