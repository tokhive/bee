//go:build windows

package localpipe

import (
	"context"
	"fmt"
	"net"
	"path/filepath"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// Name is the pipe for the device configuration at configPath.
func Name(configPath string) string {
	if abs, err := filepath.Abs(configPath); err == nil {
		configPath = abs
	}
	return NameOf(filepath.Clean(configPath))
}

// Listen serves the pipe name to the user running this process only. It
// fails when the pipe already exists, so a pipe someone else created first is
// never shared with them, and it refuses clients on other computers.
func Listen(name string) (net.Listener, error) {
	sid, err := currentUser()
	if err != nil {
		return nil, err
	}
	// A protected DACL with one entry: full access for this user, nobody else.
	return winio.ListenPipe(name, &winio.PipeConfig{SecurityDescriptor: "D:P(A;;GA;;;" + sid + ")"})
}

// Dial opens the pipe name.
func Dial(ctx context.Context, name string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, name)
}

func currentUser() (string, error) {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("read the current user: %w", err)
	}
	return user.User.Sid.String(), nil
}
