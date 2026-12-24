package session

import (
	"context"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func (s *Store) ExecutionRecords(ctx context.Context, id string) ([]storage.ExecutionRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT seq,execution_id,status,created_at FROM execution_log WHERE session_id=? ORDER BY seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var records []storage.ExecutionRecord
	for rows.Next() {
		var r storage.ExecutionRecord
		var at int64
		if err := rows.Scan(&r.Sequence, &r.ExecutionID, &r.Status, &at); err != nil {
			return nil, err
		}
		r.At = time.Unix(0, at)
		records = append(records, r)
	}
	return records, rows.Err()
}
