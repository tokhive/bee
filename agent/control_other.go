//go:build !darwin && !linux && !windows

package bee

import (
	"errors"
	"net"
	"path/filepath"
)

func controlSocketPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "control", "bee.sock")
}

// listenControl is not available on this platform.
func listenControl(string) (net.Listener, error) {
	return nil, errors.New("the local control interface is not supported on this platform")
}
