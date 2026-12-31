package platform

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-keyring/keyring"
)

// Remote contains only connection metadata. Secrets are addressed by the
// exact normalized endpoint and never serialized with this object.
type Remote struct {
	Address, Name, LastSession string
	Remember                   bool
}
type Vault interface {
	Put(address string, secret []byte) error
	Get(address string) ([]byte, error)
	Forget(address string) error
}

type SystemVault struct{}

const service = "io.afterlune.desktop.native"

var ErrVault = errors.New("system credential storage unavailable")

func account(endpoint string) string {
	return fmt.Sprintf("remote-%x", sha256.Sum256([]byte(endpoint)))
}
func (SystemVault) Put(address string, secret []byte) error {
	if len(secret) == 0 || keyring.Set(service, account(address), secret) != nil {
		return ErrVault
	}
	return nil
}
func (SystemVault) Get(address string) ([]byte, error) {
	value, err := keyring.Get(service, account(address))
	if err != nil || len(value) == 0 {
		return nil, ErrVault
	}
	return value, nil
}
func (SystemVault) Forget(address string) error {
	err := keyring.Delete(service, account(address))
	if err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return ErrVault
	}
	return nil
}

// One record per address avoids clobbering other windows' profiles.
type Profiles struct {
	Root  string
	Vault Vault
}

func (p Profiles) path(address string) string {
	return filepath.Join(p.Root, "remotes", account(address)+".json")
}
func (p Profiles) List() ([]Remote, error) {
	if !filepath.IsAbs(p.Root) {
		return nil, errors.New("profile directory unavailable")
	}
	dir := filepath.Join(p.Root, "remotes")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var items []Remote
	for _, f := range entries {
		if !f.Type().IsRegular() || !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, f.Name()))
		var r Remote
		if err != nil || json.Unmarshal(b, &r) != nil || r.Address == "" || filepath.Base(p.path(r.Address)) != f.Name() {
			return nil, errors.New("invalid remote profile")
		}
		if addr, err := Address(r.Address); err != nil || addr != r.Address {
			return nil, errors.New("invalid remote profile")
		}
		items = append(items, r)
	}
	slices.SortFunc(items, func(a, b Remote) int { return strings.Compare(a.Name, b.Name) })
	return items, nil
}
func (p Profiles) store(r Remote) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return WritePrivate(p.path(r.Address), b)
}

// Save never falls back to plaintext. The caller can keep a connection in
// memory, explicitly signalling that persistence failed.
func (p Profiles) Save(r Remote, secret []byte) error {
	if addr, err := Address(r.Address); !filepath.IsAbs(p.Root) || err != nil || addr != r.Address {
		return errors.New("profile directory unavailable")
	}
	if r.Remember {
		if len(secret) == 0 {
			return ErrVault
		}
		if err := p.Vault.Put(r.Address, secret); err != nil {
			return ErrVault
		}
	} else if old, err := p.profile(r.Address); err != nil {
		return err
	} else if old.Remember {
		if err := p.Vault.Forget(r.Address); err != nil {
			return ErrVault
		}
	}
	return p.store(r)
}
func (p Profiles) profile(address string) (Remote, error) {
	var old Remote
	raw, err := os.ReadFile(p.path(address))
	if errors.Is(err, os.ErrNotExist) {
		return old, nil
	}
	if err != nil || json.Unmarshal(raw, &old) != nil || old.Address != address {
		return Remote{}, errors.New("cannot read remote profile")
	}
	return old, nil
}
func (p Profiles) Last(address, id string) error {
	r, err := p.profile(address)
	if err != nil || r.Address == "" || id == "" {
		return err
	}
	r.LastSession = id
	return p.store(r)
}
func (p Profiles) Delete(r Remote) error {
	if r.Remember {
		if err := p.Vault.Forget(r.Address); err != nil {
			return ErrVault
		}
	}
	err := os.Remove(p.path(r.Address))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func Address(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "wss" || u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(raw, "#") {
		return "", errors.New("use a wss:// address without credentials, query or fragment")
	}
	u.Host = strings.ToLower(u.Host)
	if u.Path == "" || u.Path == "/" {
		u.Path = "/v1/runtime"
	}
	return u.String(), nil
}
