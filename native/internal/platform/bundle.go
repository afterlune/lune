// Package platform owns OS integration. Only launch helpers supplied with
// this application. Neither the workspace nor PATH selects the runtime.
package platform

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
)

type Bundle struct{ Core, PTY string }

func Locate(resources string) (Bundle, error) {
	exe, err := os.Executable()
	if err != nil {
		return Bundle{}, err
	}
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	dirs := []string{filepath.Dir(exe)}
	if filepath.IsAbs(resources) {
		dirs = append([]string{filepath.Join(resources, "bin")}, dirs...)
	}
	for _, dir := range dirs {
		path := func(name string) string { return filepath.Join(dir, name+suffix) }
		ok := true
		for _, name := range []string{"lune-core", "lune-pty", "lune-sandbox"} {
			st, err := os.Stat(path(name))
			if err != nil || !st.Mode().IsRegular() {
				ok = false
				break
			}
		}
		if ok {
			return Bundle{Core: path("lune-core"), PTY: path("lune-pty")}, nil
		}
	}
	return Bundle{}, errors.New("missing Lune application helpers")
}
