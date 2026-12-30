package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// ReadReplay reads a single snapshot without admitting work or opening a
// writable store. Callers must keep the transcript and local IDs private.
func ReadReplay(ctx context.Context, path, prefix string, visit func(json.RawMessage, json.RawMessage) error) error {
	if prefix == "" {
		return errors.New("session ID or unique prefix required")
	}
	db, err := openReadOnly(path)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id string
	if err = tx.QueryRowContext(ctx, "SELECT min(id) FROM sessions WHERE substr(id,1,length(?))=? HAVING count(*)=1", prefix, prefix).Scan(&id); errors.Is(err, sql.ErrNoRows) {
		return errors.New("missing or ambiguous session")
	} else if err != nil {
		return err
	}
	var raw, journal []byte
	err = tx.QueryRowContext(ctx, `SELECT data, (SELECT json_group_array(json(payload) ORDER BY seq) FROM usage_log WHERE session_id=sessions.id AND payload IS NOT NULL) FROM sessions WHERE id=?`, id).Scan(&raw, &journal)
	if err != nil {
		return err
	}
	raw, err = sessionHistory(id).unpack(ctx, tx, raw)
	if err != nil {
		return err
	}
	return visit(raw, journal)
}
