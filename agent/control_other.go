//go:build !darwin && !linux && !windows

package bee

import (
	"context"
	"errors"
	"net"
	"path/filepath"
)

func controlSocketPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "control", "bee.sock")
}

func dialControl(context.Context, string) (net.Conn, error) {
	return nil, errors.New("the local control interface is not supported on this platform")
}

func controlSocketSupported(string) bool { return false }

func isControlListenerAbsent(error) bool { return true }

// listenControl is not available on this platform.
func listenControl(string) (net.Listener, error) {
	return nil, errors.New("the local control interface is not supported on this platform")
}
