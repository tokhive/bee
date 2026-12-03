//go:build windows

package main

import (
	"context"
	"net"

	"github.com/tokhive/bee/localpipe"
)

// controlPath is the named pipe Bee serves for the configuration.
func controlPath(config string) string { return localpipe.Name(config) }

func listenControl(path string) (net.Listener, error) { return localpipe.Listen(path) }

func dialControl(ctx context.Context, path string) (net.Conn, error) {
	return localpipe.Dial(ctx, path)
}

// removeControl has nothing to do: a pipe goes with its listener.
func removeControl(string) {}
