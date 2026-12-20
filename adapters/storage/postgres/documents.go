package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/afterlune/lune/core/storage"
	"github.com/jackc/pgx/v5"
)

func (s *Store) GetDocument(ctx context.Context, sessionID, namespace, key string) (*storage.Document, bool, error) {
	if s == nil || s.pool == nil {
		return nil, false, errors.New("postgres session store is not open")
	}
	if sessionID == "" || namespace == "" || key == "" {
		return nil, false, errors.New("session id, namespace, and key are required")
	}
	var version, updatedAt int64
	var data []byte
	err := s.pool.QueryRow(ctx, `
		SELECT version, data, updated_at FROM session_documents
		WHERE session_id = $1 AND namespace = $2 AND doc_key = $3
	`, sessionID, namespace, key).Scan(&version, &data, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read document %s/%s: %w", namespace, key, err)
	}
	return &storage.Document{
		SessionID: sessionID,
		Namespace: namespace,
		Key:       key,
		Version:   version,
		Data:      append(json.RawMessage(nil), data...),
		UpdatedAt: time.Unix(0, updatedAt).UTC(),
	}, true, nil
}

func (s *Store) ListDocuments(ctx context.Context, sessionID, namespace string) ([]storage.Document, error) {
	if s == nil || s.pool == nil {
		return nil, errors.New("postgres session store is not open")
	}
	if sessionID == "" || namespace == "" {
		return nil, errors.New("session id and namespace are required")
	}
	rows, err := s.pool.Query(ctx, `
		SELECT doc_key, version, data, updated_at FROM session_documents
		WHERE session_id = $1 AND namespace = $2
		ORDER BY doc_key
	`, sessionID, namespace)
	if err != nil {
		return nil, fmt.Errorf("list documents %s: %w", namespace, err)
	}
	defer rows.Close()
	var docs []storage.Document
	for rows.Next() {
		var key string
		var version, updatedAt int64
		var data []byte
		if err := rows.Scan(&key, &version, &data, &updatedAt); err != nil {
			return nil, fmt.Errorf("scan document %s: %w", namespace, err)
		}
		docs = append(docs, storage.Document{
			SessionID: sessionID,
			Namespace: namespace,
			Key:       key,
			Version:   version,
			Data:      append(json.RawMessage(nil), data...),
			UpdatedAt: time.Unix(0, updatedAt).UTC(),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate documents %s: %w", namespace, err)
	}
	return docs, nil
}

func (s *Store) MutateDocument(
	ctx context.Context,
	sessionID, namespace, key, receiptKey string,
	mutate func(current *storage.Document) (next *storage.Document, err error),
	event func(next *storage.Document) json.RawMessage,
) (*storage.Document, bool, error) {
	if s == nil || s.pool == nil {
		return nil, false, errors.New("postgres session store is not open")
	}
	if sessionID == "" || namespace == "" || key == "" || mutate == nil {
		return nil, false, errors.New("session id, namespace, key, and mutate function are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("begin document mutation: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := advisoryLockSessionTx(ctx, tx, sessionID); err != nil {
		return nil, false, err
	}
	if err := checkLeaseFenceTx(ctx, tx, sessionID); err != nil {
		return nil, false, err
	}

	var current *storage.Document
	var version, updatedAt int64
	var data []byte
	err = tx.QueryRow(ctx, `
		SELECT version, data, updated_at FROM session_documents
		WHERE session_id = $1 AND namespace = $2 AND doc_key = $3
		FOR UPDATE
	`, sessionID, namespace, key).Scan(&version, &data, &updatedAt)
	if err == nil {
		current = &storage.Document{
			SessionID: sessionID,
			Namespace: namespace,
			Key:       key,
			Version:   version,
			Data:      append(json.RawMessage(nil), data...),
			UpdatedAt: time.Unix(0, updatedAt).UTC(),
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, fmt.Errorf("read document %s/%s: %w", namespace, key, err)
	}

	now := time.Now().UTC()
	if receiptKey != "" {
		tag, err := tx.Exec(ctx, `
			INSERT INTO session_document_receipts (session_id, namespace, doc_key, receipt_key, created_at)
			VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING
		`, sessionID, namespace, key, receiptKey, now.UnixNano())
		if err != nil {
			return nil, false, fmt.Errorf("record document receipt: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return current, false, nil
		}
	}

	next, err := mutate(current)
	if err != nil {
		return nil, false, err
	}
	if next == nil {
		if _, err := tx.Exec(ctx, `
			DELETE FROM session_documents WHERE session_id = $1 AND namespace = $2 AND doc_key = $3
		`, sessionID, namespace, key); err != nil {
			return nil, false, fmt.Errorf("delete document %s/%s: %w", namespace, key, err)
		}
	} else {
		if !json.Valid(next.Data) {
			return nil, false, errors.New("document data must be valid JSON")
		}
		nextVersion := int64(1)
		if current != nil {
			nextVersion = current.Version + 1
		}
		stored := *next
		stored.SessionID = sessionID
		stored.Namespace = namespace
		stored.Key = key
		stored.Version = nextVersion
		stored.Data = append(json.RawMessage(nil), next.Data...)
		stored.UpdatedAt = now
		if _, err := tx.Exec(ctx, `
			INSERT INTO session_documents (session_id, namespace, doc_key, version, data, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (session_id, namespace, doc_key) DO UPDATE SET
				version = EXCLUDED.version,
				data = EXCLUDED.data,
				updated_at = EXCLUDED.updated_at
		`, sessionID, namespace, key, stored.Version, []byte(stored.Data), now.UnixNano()); err != nil {
			return nil, false, fmt.Errorf("upsert document %s/%s: %w", namespace, key, err)
		}
		next = &stored
	}

	if event != nil {
		payload := event(next)
		if len(payload) > 0 {
			if !json.Valid(payload) {
				return nil, false, errors.New("document event payload must be valid JSON")
			}
			if _, err := appendRuntimeEventTx(ctx, tx, sessionID, payload, now); err != nil {
				return nil, false, err
			}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("commit document mutation: %w", err)
	}
	return next, true, nil
}

func (s *Store) DeleteDocuments(ctx context.Context, sessionID, namespace string) error {
	if s == nil || s.pool == nil {
		return errors.New("postgres session store is not open")
	}
	if sessionID == "" || namespace == "" {
		return errors.New("session id and namespace are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin document delete: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := advisoryLockSessionTx(ctx, tx, sessionID); err != nil {
		return err
	}
	if err := checkLeaseFenceTx(ctx, tx, sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM session_document_receipts WHERE session_id = $1 AND namespace = $2`, sessionID, namespace); err != nil {
		return fmt.Errorf("delete document receipts %s: %w", namespace, err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM session_documents WHERE session_id = $1 AND namespace = $2`, sessionID, namespace); err != nil {
		return fmt.Errorf("delete documents %s: %w", namespace, err)
	}
	return tx.Commit(ctx)
}
