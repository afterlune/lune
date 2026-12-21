package settings

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	codingworkspace "github.com/afterlune/lune/ext/coding/workspace"
)

var legacyUserConfigEntries = []string{
	"config.json",
	"settings.db",
	"logs",
	"model-credentials",
}

// CheckNoLegacyUserData fails closed when legacy user-level Lune data exists
// (for example under XDG_CONFIG_HOME/lune, APPDATA/lune, macOS Application
// Support, or ~/.local/share/lune/web-host) and ~/.lune/config.json has not
// been set up. Legacy layouts are not migrated automatically.
func CheckNoLegacyUserData() error {
	newDir, err := codingworkspace.UserDataDir()
	if err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(newDir, "config.json")); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect user config directory %s: %w", newDir, err)
	}

	if configBase, cfgErr := os.UserConfigDir(); cfgErr == nil && strings.TrimSpace(configBase) != "" {
		legacyDir := filepath.Join(configBase, "lune")
		if filepath.Clean(legacyDir) != filepath.Clean(newDir) {
			for _, name := range legacyUserConfigEntries {
				target := filepath.Join(legacyDir, name)
				if _, err := os.Lstat(target); err == nil {
					return fmt.Errorf("legacy user data found at %s; Lune now stores user data under %s and legacy locations are not supported or migrated — remove or archive %s before continuing", target, newDir, legacyDir)
				} else if !errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("inspect legacy user data at %s: %w", target, err)
				}
			}
		}
	}

	if home, homeErr := os.UserHomeDir(); homeErr == nil && strings.TrimSpace(home) != "" {
		webHost := filepath.Join(home, ".local", "share", "lune", "web-host")
		if _, err := os.Lstat(webHost); err == nil {
			return fmt.Errorf("legacy web host data found at %s; Lune now stores user data under %s and legacy locations are not supported or migrated — remove or archive %s before continuing", webHost, newDir, webHost)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect legacy web host data at %s: %w", webHost, err)
		}
	}
	return nil
}
