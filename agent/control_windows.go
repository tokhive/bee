//go:build windows

package bee

import (
	"net"

	"github.com/tokhive/bee/localpipe"
)

// controlSocketPath is the named pipe a Bee using the device configuration at
// configPath serves its control interface on.
func controlSocketPath(configPath string) string {
	return localpipe.Name(configPath)
}

// listenControl serves the pipe to the user running Bee only. The caller
// holds the configuration lock, so no other Bee of this configuration serves
// it; a pipe that exists anyway belongs to someone else and is refused.
func listenControl(path string) (net.Listener, error) {
	return localpipe.Listen(path)
}
