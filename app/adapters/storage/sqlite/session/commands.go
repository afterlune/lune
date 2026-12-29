package session

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/afterlune/lune/app/internal/host/storage"
)

// The expressions must match the indexes verbatim. Queries read the index
// keys, never the output or terminal screen stored in the document body.
const (
	commandDocs        = `namespace='` + storage.CommandNamespace + `'`
	commandInfo        = `json_extract(CAST(data AS TEXT),'$.info')`
	commandStatus      = `json_extract(CAST(data AS TEXT),'$.info.status')`
	commandExecution   = `json_extract(CAST(data AS TEXT),'$.info.execution_id')`
	commandInvocation  = `json_extract(CAST(data AS TEXT),'$.info.invocation_id')`
	commandAgent       = `json_extract(CAST(data AS TEXT),'$.info.agent_id')`
	commandBackground  = `coalesce(json_extract(CAST(data AS TEXT),'$.info.background'),0)`
	commandSupervised  = `coalesce(json_extract(CAST(data AS TEXT),'$.supervised'),0)`
	commandHeaderIndex = `CREATE INDEX IF NOT EXISTS command_headers ON session_documents(session_id,` +
		commandStatus + `,` + commandExecution + `,` + commandInvocation + `,doc_key,` + commandSupervised + `,` + commandInfo + `) WHERE ` + commandDocs
	commandOwnerIndex = `CREATE INDEX IF NOT EXISTS command_owners ON session_documents(session_id,` +
		commandBackground + `,` + commandExecution + `,` + commandAgent + `) WHERE ` + commandDocs
	commandHeaderQuery = `SELECT doc_key,` + commandSupervised + `,` + commandInfo +
		` FROM session_documents INDEXED BY command_headers WHERE ` + commandDocs + ` AND session_id=?`
	activeFilter = commandStatus + ` IN ('running','stopping')`
)

func (s *Store) CommandHeaders(ctx context.Context, q storage.CommandQuery) ([]storage.CommandHeader, error) {
	if q.SessionID == "" {
		return nil, errors.New("command session is required")
	}
	sql := commandHeaderQuery
	args := []any{q.SessionID}
	if q.ID != "" {
		sql += " AND doc_key=?"
		args = append(args, q.ID)
	}
	if q.ActiveOnly {
		sql += " AND " + activeFilter
	}
	if q.ExecutionID != "" {
		sql += " AND " + commandExecution + "=?"
		args = append(args, q.ExecutionID)
	}
	if q.InvocationID != "" {
		sql += " AND " + commandInvocation + "=?"
		args = append(args, q.InvocationID)
	}
	rows, err := s.db.QueryContext(ctx, sql+" ORDER BY doc_key", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []storage.CommandHeader
	for rows.Next() {
		var key string
		var data []byte
		var h storage.CommandHeader
		if err := rows.Scan(&key, &h.Supervised, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &h.Info); err != nil || !h.Valid(q.SessionID, key) || !q.Matches(h.Info) {
			return nil, errors.New("invalid command metadata")
		}
		list = append(list, h)
	}
	return list, rows.Err()
}

const ownerQuery = `SELECT 1 FROM session_documents INDEXED BY command_owners WHERE ` + commandDocs + ` AND session_id=?`

func (s *Store) HasReadableCommand(ctx context.Context, session, execution, agent string) (bool, error) {
	if session == "" {
		return false, errors.New("command session is required")
	}
	query := ownerQuery + " AND " + commandBackground + "=0"
	args := []any{session}
	if execution != "" {
		query += " AND " + commandExecution + "=?"
		args = append(args, execution)
	}
	if agent != "" {
		query += " AND " + commandAgent + "=?"
		args = append(args, agent)
	}
	var exists bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS("+query+" UNION ALL "+ownerQuery+" AND "+commandBackground+"=1)", append(args, session)...).Scan(&exists)
	return exists, err
}

// ActiveCommandSessions includes managed children and background services.
func (s *Store) ActiveCommandSessions(ctx context.Context, workspace string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT session_id FROM session_documents INDEXED BY command_headers WHERE `+
		commandDocs+` AND `+activeFilter+` AND `+commandSupervised+`=1 AND session_id IN (SELECT id FROM sessions WHERE workspace=?)`, workspace)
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
