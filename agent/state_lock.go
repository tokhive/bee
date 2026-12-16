package bee

import (
	"errors"
	"fmt"
	"os"
)

// lockHeldError is a lock another process holds, as opposed to one that could
// not be taken for any other reason.
type lockHeldError struct{ err error }

func (e *lockHeldError) Error() string { return e.err.Error() }
func (e *lockHeldError) Unwrap() error { return e.err }

// errLockHeld matches a lockHeldError with errors.Is.
var errLockHeld = errors.New("lock held by another process")

func (e *lockHeldError) Is(target error) bool { return target == errLockHeld }

// beeAlreadyRunningLine is the first line Bee prints when another process
// holds the device configuration. install.sh matches it exactly, as a whole
// line, to offer handing that Bee over to the background service, so it must
// not change.
const beeAlreadyRunningLine = "a Bee process is already running with this configuration"

// ErrAlreadyRunning is the error a command ends with when another Bee holds
// its device configuration. The command line prints it as it is, for bee run
// too, so that its first line stands alone for install.sh.
var ErrAlreadyRunning = errors.New(beeAlreadyRunningLine)

// deviceInUse says whether another Bee runs with this device configuration
// now, by trying its lock for a moment. A configuration not saved yet has no
// Bee and gets no lock file.
func deviceInUse(configPath string) bool {
	if _, err := os.Stat(configPath); err != nil {
		return false
	}
	unlock, err := lockState(configPath)
	if err != nil {
		return errors.Is(err, errLockHeld)
	}
	unlock()
	return false
}

// lockDevice takes the device configuration's lock for a command that writes
// it or runs as this device. Another Bee holding it is the usual reason it is
// taken, and gets words a provider can act on instead of the lock's.
func lockDevice(configPath string) (func(), error) {
	unlock, err := lockState(configPath)
	if errors.Is(err, errLockHeld) {
		return nil, fmt.Errorf("%w\nIt is the background service or bee run in another terminal. See it with bee status, or sudo systemctl status tokhive-bee on Linux; stop it before running this command, or restart the service with sudo systemctl restart tokhive-bee to apply new settings.", ErrAlreadyRunning)
	}
	return unlock, err
}
