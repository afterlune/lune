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

// The settings database contains only the key reference and authenticated
// ciphertext. Losing access to an existing key must never rotate it silently.
const configKeyName = "config.encryption-key"

func (s *Store) configCipher(create bool) (cipher.AEAD, error) {
	var ref string
	err := s.db.QueryRow("SELECT value FROM app_settings WHERE key=?", configKeyName).Scan(&ref)
	if errors.Is(err, sql.ErrNoRows) && create {
		var id [16]byte
		var key [32]byte
		rand.Read(id[:])
		rand.Read(key[:])
		name := hex.EncodeToString(id[:])
		backend := "file"
		if s.user && keyring.Available() {
			backend = "keyring"
			err = keyring.Set(modelAccountKeyringService, name, key[:])
		} else {
			err = s.writeModelCredentialFile(name, key[:])
		}
		if err != nil {
			return nil, ErrModelAccountStorageUnavailable
		}
		res, err := s.db.Exec("INSERT OR IGNORE INTO app_settings(key,value) VALUES(?,?)", configKeyName, backend+":"+name)
		if err != nil {
			s.removeModelCredential(backend, name)
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n == 0 {
			s.removeModelCredential(backend, name)
		}
		return s.configCipher(false)
	}
	if err != nil {
		return nil, ErrModelAccountStorageUnavailable
	}
	backend, name, _ := strings.Cut(ref, ":")
	var key []byte
	switch backend {
	case "file":
		key, err = s.readModelCredentialFile(name)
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

func (s *Store) encodeWebSecret(scope, name, text string) (string, []byte, error) {
	if SecretsProtected() {
		data, err := ProtectSecret(text)
		return "dpapi", data, err
	}
	aead, err := s.configCipher(true)
	if err != nil {
		return "", nil, err
	}
	return "gcm", aead.Seal(nil, nil, []byte(text), []byte(scope+"\x00"+name)), nil
}
