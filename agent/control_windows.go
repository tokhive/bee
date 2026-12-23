//go:build windows

package bee

import (
	"context"
	"errors"
	"net"
	"os"
	"syscall"

	"github.com/tokhive/bee/localpipe"
)

// controlSocketPath is the named pipe a Bee using the device configuration at
// configPath serves its control interface on.
func controlSocketPath(configPath string) string {
	return localpipe.Name(configPath)
}

func dialControl(ctx context.Context, path string) (net.Conn, error) {
	return localpipe.Dial(ctx, path)
}

func controlSocketSupported(path string) bool {
	return path != ""
}

func isControlListenerAbsent(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ERROR_FILE_NOT_FOUND)
}

// listenControl serves the pipe to the user running Bee only. The caller
// holds the configuration lock, so no other Bee of this configuration serves
// it; a pipe that exists anyway belongs to someone else and is refused.
func listenControl(path string) (net.Listener, error) {
	return localpipe.Listen(path)
}
