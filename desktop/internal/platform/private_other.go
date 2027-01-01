//go:build !windows

package platform

import (
	"crypto/rand"
	"encoding/hex"
	"github.com/go-keyring/keyring"
)

func wrapPrivateKey(key []byte) ([]byte, error) {
	var id [16]byte
	rand.Read(id[:])
	if !keyring.Available() {
		return nil, ErrVault
	}
	return id[:], keyring.Set(service, "local-"+hex.EncodeToString(id[:]), key)
}
func unwrapPrivateKey(env []byte) ([]byte, error) {
	if len(env) != 16 {
		return nil, ErrVault
	}
	return keyring.Get(service, "local-"+hex.EncodeToString(env))
}
