//go:build unix

package bee

import (
	"os/exec"
	"strings"
	"testing"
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
