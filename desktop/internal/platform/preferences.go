package platform

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

type Preferences struct {
	Theme                        string
	MuteNotifications            bool
	Bindings                     string
	BodySize, CodeSize           int
	Details, CompactUsage, Steer bool
	Shortcut                     string
	Sidebar, Unified             bool
	SidebarWidth, PanelWidth     float32
}

func Defaults() Preferences {
	return Preferences{Theme: "system", BodySize: 14, CodeSize: 12, Shortcut: "CommandOrControl+Shift+Space", Sidebar: true, Unified: true, SidebarWidth: 280, PanelWidth: 648}
}
func (p Preferences) valid() bool {
	return (p.Theme == "dark" || p.Theme == "light" || p.Theme == "system") && p.BodySize >= 12 && p.BodySize <= 18 && p.CodeSize >= 10 && p.CodeSize <= 16 && p.SidebarWidth > 0 && p.PanelWidth > 0
}

func LoadPreferences(dir string) (Preferences, error) {
	p := Defaults()
	if !filepath.IsAbs(dir) {
		return p, errors.New("preferences directory is unavailable")
	}
	b, err := os.ReadFile(filepath.Join(dir, "preferences.json"))
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil || json.Unmarshal(b, &p) != nil || !p.valid() {
		return Defaults(), errors.New("cannot load desktop preferences")
	}
	return p, nil
}
func (p Preferences) Save(dir string) error {
	if !p.valid() {
		return errors.New("invalid desktop preferences")
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return WritePrivate(filepath.Join(dir, "preferences.json"), b)
}
