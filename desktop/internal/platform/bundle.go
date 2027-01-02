// Package platform owns OS integration. Only launch helpers supplied with
// this application. Neither the workspace nor PATH selects the runtime.
package platform

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"github.com/afterlune/lune/app/local"
)

type Bundle struct {
	Core                 *local.Host
	Sandbox, Engram, PTY string
}

func Locate() (Bundle, error) {
	exe, err := os.Executable()
	if err != nil {
		return Bundle{}, err
	}
	parent := filepath.Dir(exe)
	dirs := []string{filepath.Join(parent, "bin"), parent}
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	if runtime.GOOS == "darwin" && filepath.Base(parent) == "MacOS" {
		dirs = []string{filepath.Join(parent, "..", "Resources", "bin")}
	}
	for _, dir := range dirs {
		if !contains(dir, suffix) {
			continue
		}
		return Bundle{Engram: filepath.Join(dir, "engram"+suffix), Sandbox: filepath.Join(dir, "lune-sandbox"+suffix), PTY: filepath.Join(dir, "lune-pty"+suffix)}, nil
	}
	return Bundle{}, errors.New("missing Lune application helpers")
}
func contains(dir, suffix string) bool {
	for _, name := range []string{"lune-pty", "lune-sandbox", "engram"} {
		st, err := os.Lstat(filepath.Join(dir, name+suffix))
		if err != nil || !st.Mode().IsRegular() {
			return false
		}
	}
	return true
}
