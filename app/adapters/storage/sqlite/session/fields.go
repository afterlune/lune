package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

// These fixed ownership groups build their SQL once. They are not caller
// supplied projections; adding a session field does not change existing groups.
var (
	settingsFields      = fieldStatements(storage.FieldSettings)
	usageFields         = fieldStatements(storage.UsageFields()...)
	taskUsageFields     = fieldStatements(storage.FieldTaskUsage)
	approvalFields      = fieldStatements(storage.FieldApprovals)
	pathGrantFields     = fieldStatements(storage.FieldPathGrants)
	approvalGrantFields = fieldStatements(storage.ApprovalGrantFields()...)
)

type fieldSQL struct{ selectSQL, updateSQL string }

func fieldProjection(fields ...string) string {
	var projections []string
	for _, field := range fields {
		projections = append(projections, "'"+field+"', json_extract(CAST(data AS TEXT), '$."+field+"')")
	}
	return "SELECT json_object(" + strings.Join(projections, ",") + ") FROM sessions"
}

func fieldStatements(fields ...string) fieldSQL {
	var assignments []string
	for _, field := range fields {
		assignments = append(assignments, "'$."+field+"', updated.value -> '$."+field+"'")
	}
	return fieldSQL{
		selectSQL: fieldProjection(fields...) + " WHERE id=? AND workspace=?",
		updateSQL: "WITH updated(value) AS MATERIALIZED (VALUES(jsonb(?))) UPDATE sessions SET data=CAST((SELECT json_set(CAST(sessions.data AS TEXT)," + strings.Join(assignments, ",") + ") FROM updated) AS BLOB),updated_at=? WHERE id=? AND workspace=?",
	}
}

// ReadUsage visits only request usage and session totals for unarchived root
// sessions, without initializing the database or reading conversation fields.
func ReadUsage(ctx context.Context, path string, visit func(json.RawMessage) error) error {
	db, err := openReadOnly(path)
	if err != nil {
		return err
	}
	defer db.Close()
	query := fieldProjection(storage.FieldUsageRequests, storage.FieldSessionUsage) + " WHERE " + visibleSessionSQL
	rows, err := db.QueryContext(ctx, query, false)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return err
		}
		if err := visit(data); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *Store) UpdateSettings(ctx context.Context, id, workspace string, settings json.RawMessage) error {
	if !json.Valid(settings) {
		return errors.New("settings must be valid JSON")
	}
	return s.modifyFields(ctx, id, workspace, settingsFields, func(json.RawMessage) (json.RawMessage, error) {
		return json.Marshal(map[string]json.RawMessage{storage.FieldSettings: settings})
	})
}

func (s *Store) ModifyUsage(ctx context.Context, id, workspace string, mutate func(json.RawMessage) (json.RawMessage, error)) error {
	return s.modifyFields(ctx, id, workspace, usageFields, mutate)
}

func (s *Store) ResetTaskUsage(ctx context.Context, id, workspace string) error {
	return s.modifyFields(ctx, id, workspace, taskUsageFields, storage.ResetTaskUsage)
}

func (s *Store) ModifyApprovals(ctx context.Context, id, workspace string, mutate func(json.RawMessage) (json.RawMessage, error)) error {
	return s.modifyFields(ctx, id, workspace, approvalFields, mutate)
}

func (s *Store) ModifyPathGrants(ctx context.Context, id, workspace string, mutate func(json.RawMessage) (json.RawMessage, error)) error {
	return s.modifyFields(ctx, id, workspace, pathGrantFields, mutate)
}

// modifyFields reads and writes only the named ownership group in one write
// transaction. Mutators are pure: they must not call back into the Store.
func (s *Store) modifyFields(ctx context.Context, id, workspace string, statements fieldSQL, mutate func(json.RawMessage) (json.RawMessage, error)) error {
	if s == nil || s.db == nil || ctx == nil || id == "" || workspace == "" || mutate == nil {
		return errors.New("store, context, session identity, and mutation are required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := modifyFieldsTx(ctx, tx, id, workspace, statements, mutate); err != nil {
		return err
	}
	return tx.Commit()
}

func modifyFieldsTx(ctx context.Context, tx *sql.Tx, id, workspace string, statements fieldSQL, mutate func(json.RawMessage) (json.RawMessage, error)) error {
	var previous []byte
	err := tx.QueryRowContext(ctx, statements.selectSQL, id, workspace).Scan(&previous)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("session %q does not exist in workspace", id)
	}
	if err != nil {
		return err
	}
	updated, err := mutate(previous)
	if err != nil {
		return err
	}
	// Keep JSON interpretation in SQLite. The JSON arrow preserves scalar,
	// object, array, and null values without copying each field through a Go map.
	if _, err := tx.ExecContext(ctx, statements.updateSQL, string(updated), time.Now().UnixNano(), id, workspace); err != nil {
		return err
	}
	return nil
}
