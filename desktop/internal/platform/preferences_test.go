package platform

import (
	"bytes"
	"crypto/rand"
	"image"
	"image/jpeg"
	"os"
	"testing"
)

type memoryVault struct {
	secrets map[string][]byte
	locked  bool
}

func (v *memoryVault) Put(s string, b []byte) error {
	if v.locked {
		return ErrVault
	}
	v.secrets[s] = bytes.Clone(b)
	return nil
}
func (v *memoryVault) Get(s string) ([]byte, error) {
	if v.locked {
		return nil, ErrVault
	}
	return bytes.Clone(v.secrets[s]), nil
}
func (v *memoryVault) Forget(s string) error {
	if v.locked {
		return ErrVault
	}
	delete(v.secrets, s)
	return nil
}

func TestProfileNeverPersistsCredential(t *testing.T) {
	root := t.TempDir()
	vault := &memoryVault{secrets: map[string][]byte{}}
	p := Profiles{root, vault}
	r := Remote{Address: "wss://example.org/v1/runtime", Name: "Example", Remember: true}
	key := []byte(rand.Text())
	vault.locked = true
	if p.Save(r, key) == nil {
		t.Fatal("silent fallback")
	}
	if items, err := p.List(); err != nil || len(items) > 0 {
		t.Fatal("saved a profile despite locked vault")
	}
	vault.locked = false
	if err := p.Save(r, key); err != nil {
		t.Fatal(err)
	}
	if err := p.Last(r.Address, "session"); err != nil {
		t.Fatal(err)
	}
	items, err := p.List()
	if err != nil || len(items) != 1 || items[0].LastSession != "session" {
		t.Fatal("incomplete metadata")
	}
	b, err := os.ReadFile(p.path(r.Address))
	if err != nil || bytes.Contains(b, key) || !bytes.Equal(vault.secrets[r.Address], key) {
		t.Fatal("unexpected credential destination")
	}
	r.Remember = false
	if err := p.Save(r, key); err != nil || len(vault.secrets) > 0 {
		t.Fatal("credential was retained")
	}
	if err := p.Delete(r); err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{"ws://example.org", "wss://name@example.org", "wss://example.org?query"} {
		r.Address = address
		if p.Save(r, key) == nil {
			t.Fatal("accepted an unsafe remote profile")
		}
	}
}

func TestPreferencesAndScreenshot(t *testing.T) {
	root := t.TempDir()
	p := Defaults()
	p.Steer = true
	p.Details = true
	p.Theme = "dark"
	if err := p.Save(root); err != nil {
		t.Fatal(err)
	}
	again, err := LoadPreferences(root)
	if err != nil || again != p {
		t.Fatal("preferences changed")
	}
	p.CodeSize = 100
	if p.Save(root) == nil {
		t.Fatal("invalid type size")
	}
	b, err := encodeShot(image.NewRGBA(image.Rect(3, 5, 3100, 2210)))
	if err != nil {
		t.Fatal(err)
	}
	info, err := jpeg.DecodeConfig(bytes.NewReader(b))
	if err != nil || len(b) > 2<<20 || max(info.Width, info.Height) != 2048 {
		t.Fatalf("screenshot dimensions %v · %v", info, err)
	}
}
