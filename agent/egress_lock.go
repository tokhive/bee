package bee

import (
	"bytes"
	"errors"
	"os"
	"time"
)

// egressLockWait is how long a change to the egress configuration waits for
// another one to finish. A change holds the lock only while it reads and
// writes files, so a longer wait means something is stuck.
var egressLockWait = 5 * time.Second

// lockEgress keeps the egress configuration at path from being changed by
// another process, or by another part of this one, until unlock. Whoever
// changes the file holds it from reading what is there to replacing it, and
// never while waiting for the provider to answer or for the network. It guards
// api_keys.json as well, which is changed together with the keys named there.
//
// It is not the device configuration's lock, which a running Bee holds for as
// long as it runs: what Bee supplies may be changed meanwhile. The lock file
// stays beside the egress configuration, which itself comes and goes with
// what it supplies.
//
// The lock is not reentrant: taking it again before unlock fails after
// egressLockWait. A function called with it held says so in its comment.
func lockEgress(path string) (unlock func(), err error) {
	deadline := time.Now().Add(egressLockWait)
	for {
		unlock, err = lockState(path)
		if !errors.Is(err, errLockHeld) {
			return unlock, err
		}
		if !time.Now().Before(deadline) {
			return nil, failCause("BEE-CONFIG-BUSY", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// egressSnapshot is what the egress configuration at path holds, nil only when
// there is none, for replaceEgress to tell whether it changed since.
func egressSnapshot(path string) ([]byte, error) {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return readEgressFile(path)
}

// replaceEgress writes the whole egress configuration at path, unless it no
// longer holds before, the snapshot raw was made from: the provider answered
// questions since, and another change made meanwhile must not be lost.
func replaceEgress(path string, before, raw []byte) error {
	unlock, err := lockEgress(path)
	if err != nil {
		return err
	}
	defer unlock()
	return replaceEgressLocked(path, before, raw)
}

// replaceEgressLocked is replaceEgress for a caller that holds lockEgress. It
// still compares, as an editor does not take the lock.
func replaceEgressLocked(path string, before, raw []byte) error {
	current, err := egressSnapshot(path)
	if err != nil {
		return err
	}
	if (current == nil) != (before == nil) || !bytes.Equal(current, before) {
		return fail("BEE-CONFIG-CHANGED", path)
	}
	return writePrivateFile(path, raw, ".egress-*")
}
