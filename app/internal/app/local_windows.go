package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

func privateDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("invalid service directory")
	}
	return nil
}

// A new private pipe name on each launch prevents a different local user
// from reserving a predictable endpoint before the authenticated host starts.
func pipeName(dir string) (string, error) {
	key, err := os.ReadFile(filepath.Join(dir, "access"))
	if err != nil || len(key) == 0 {
		return "", errors.New("local service is unavailable")
	}
	return fmt.Sprintf(`\\.\pipe\lune-%x`, sha256.Sum256(key)), nil
}
func listenLocal(dir string) (net.Listener, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	name, err := pipeName(dir)
	if err != nil {
		return nil, err
	}
	return winio.ListenPipe(name, &winio.PipeConfig{SecurityDescriptor: "D:P(D;;GA;;;NU)(A;;GA;;;" + user.User.Sid.String() + ")"})
}
func dialLocal(ctx context.Context, dir string) (net.Conn, error) {
	name, err := pipeName(dir)
	if err != nil {
		return nil, err
	}
	return winio.DialPipeContext(ctx, name)
}
