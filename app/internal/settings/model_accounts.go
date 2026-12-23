package settings

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"

	"github.com/go-keyring/keyring"
)

const modelAccountKeyringService = "lune-model-accounts"

var ErrModelAccountStorageUnavailable = errors.New("a secure credential store is unavailable")

func (s *Store) ModelAccountIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id FROM model_accounts ORDER BY rowid")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// EditModelAccount serializes credential updates across terminal processes.
// edit returns the original bytes for a read or nil to remove the credential.
func (s *Store) EditModelAccount(ctx context.Context, id string, edit func([]byte) ([]byte, error)) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")

	var encoding string
	var stored []byte
	err = conn.QueryRowContext(ctx, "SELECT encoding, credential FROM model_accounts WHERE id = ?", id).Scan(&encoding, &stored)
	var previous []byte
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case encoding == "dpapi":
		var decrypted string
		decrypted, err = UnprotectSecret(stored)
		previous = []byte(decrypted)
	case encoding == "keyring":
		previous, err = keyring.Get(modelAccountKeyringService, string(stored))
	case encoding == "file":
		previous, err = s.readModelCredentialFile(string(stored))
	default:
		return errors.New("unrecognized model credential storage")
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return errors.New("could not unlock the saved model connection")
	}

	next, err := edit(previous)
	if err != nil {
		return err
	}
	if bytes.Equal(next, previous) {
		return nil
	}
	var newEncoding, newRef string
	switch {
	case next == nil:
		_, err = conn.ExecContext(ctx, "DELETE FROM model_accounts WHERE id = ?", id)
	case SecretsProtected():
		var encrypted []byte
		encrypted, err = ProtectSecret(string(next))
		if err == nil {
			_, err = conn.ExecContext(ctx, modelAccountUpsert, id, "dpapi", encrypted)
		} else {
			return ErrModelAccountStorageUnavailable
		}
	default:
		var ref [16]byte
		if _, err = rand.Read(ref[:]); err != nil {
			return err
		}
		newRef = hex.EncodeToString(ref[:])
		newEncoding = "keyring"
		// Keep using the same backend on refresh. Only a new connection can
		// fall back to owner-only files when the OS keyring cannot save it.
		if encoding == "file" || (encoding == "" && !keyring.Available()) {
			newEncoding = "file"
			err = s.writeModelCredentialFile(newRef, next)
		} else if err = keyring.Set(modelAccountKeyringService, newRef, next); err != nil && encoding == "" {
			newEncoding = "file"
			err = s.writeModelCredentialFile(newRef, next)
		}
		if err != nil {
			return errors.Join(ErrModelAccountStorageUnavailable, err)
		}
		_, err = conn.ExecContext(ctx, modelAccountUpsert, id, newEncoding, []byte(newRef))
	}
	if err == nil {
		_, err = conn.ExecContext(ctx, "COMMIT")
	}
	if err != nil {
		s.removeModelCredential(newEncoding, newRef)
		return err
	}
	s.removeModelCredential(encoding, string(stored))
	return nil
}

const modelAccountUpsert = `INSERT INTO model_accounts (id, encoding, credential) VALUES (?, ?, ?)
ON CONFLICT (id) DO UPDATE SET encoding = excluded.encoding, credential = excluded.credential`

func (s *Store) ModelAccountHostID(ctx context.Context, candidate string) (string, error) {
	const key = "terminal.modelAccounts.hostID"
	if _, err := s.db.ExecContext(ctx, "INSERT OR IGNORE INTO app_settings (key, value) VALUES (?, ?)", key, candidate); err != nil {
		return "", err
	}
	var id string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM app_settings WHERE key = ?", key).Scan(&id)
	return id, err
}
