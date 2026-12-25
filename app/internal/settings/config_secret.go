package settings

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/go-keyring/keyring"
)

// Read the endpoint, credential and inherited settings from one SQLite
// snapshot. A different client can replace all three while we resolve a model.
type configTx struct {
	*sql.Tx
	store                     *Store
	newKeyBackend, newKeyName string
}

func (s *Store) beginConfig() (*configTx, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	return &configTx{Tx: tx, store: s}, nil
}

func (c *configTx) close() {
	// Keyring and file creation happen outside SQLite. Only discard a newly
	// allocated key on confirmed rollback, never on an ambiguous commit.
	if c.Rollback() == nil && c.newKeyName != "" {
		c.store.removeModelCredential(c.newKeyBackend, c.newKeyName)
	}
}

// The settings database contains only the key reference and authenticated
// ciphertext. Losing access to an existing key must never rotate it silently.
const configKeyName = "config.encryption-key"

func (c *configTx) configCipher(create bool) (cipher.AEAD, error) {
	var ref string
	err := c.QueryRow("SELECT value FROM app_settings WHERE key=?", configKeyName).Scan(&ref)
	if errors.Is(err, sql.ErrNoRows) && create {
		var id [16]byte
		var key [32]byte
		rand.Read(id[:])
		rand.Read(key[:])
		name := hex.EncodeToString(id[:])
		backend := "file"
		if c.store.user && keyring.Available() {
			backend = "keyring"
			err = keyring.Set(modelAccountKeyringService, name, key[:])
		} else {
			err = c.store.writeModelCredentialFile(name, key[:])
		}
		if err != nil {
			return nil, ErrModelAccountStorageUnavailable
		}
		c.newKeyBackend, c.newKeyName = backend, name
		if _, err = c.Exec("INSERT INTO app_settings(key,value) VALUES(?,?)", configKeyName, backend+":"+name); err != nil {
			return nil, err
		}
		return c.configCipher(false)
	}
	if err != nil {
		return nil, ErrModelAccountStorageUnavailable
	}
	backend, name, _ := strings.Cut(ref, ":")
	var key []byte
	switch backend {
	case "file":
		key, err = c.store.readModelCredentialFile(name)
	case "keyring":
		key, err = keyring.Get(modelAccountKeyringService, name)
	default:
		return nil, ErrModelAccountStorageUnavailable
	}
	if err != nil || len(key) != 32 {
		return nil, ErrModelAccountStorageUnavailable
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (c *configTx) encodeWebSecret(scope, name, text string) (string, []byte, error) {
	if SecretsProtected() {
		data, err := ProtectSecret(text)
		return "dpapi", data, err
	}
	aead, err := c.configCipher(true)
	if err != nil {
		return "", nil, err
	}
	return "gcm", aead.Seal(nil, nil, []byte(text), []byte(scope+"\x00"+name)), nil
}
