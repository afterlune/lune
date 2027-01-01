package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"

	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/taskdiff"
)

func saveTaskChange(ctx context.Context, tx *sql.Tx, session, id string, w taskdiff.Write) error {
	var e taskdiff.Entry
	var raw, baseline []byte
	err := tx.QueryRowContext(ctx, `SELECT entry,baseline FROM task_changes WHERE session_id=? AND execution_id=? AND path=?`, session, id, w.Path).Scan(&raw, &baseline)
	remaining := taskdiff.MaxBaselineBytes
	if errors.Is(err, sql.ErrNoRows) {
		var used int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(length(baseline)),0) FROM task_changes WHERE session_id=? AND execution_id=?`, session, id).Scan(&used); err != nil {
			return err
		}
		remaining -= used
	} else if err != nil {
		return err
	} else {
		if err := json.Unmarshal(raw, &e); err != nil {
			return err
		}
		e.Baseline = string(baseline)
	}
	e = taskdiff.Fold(e, w, remaining)
	raw, err = json.Marshal(e)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO task_changes(session_id,execution_id,path,entry,baseline,visible) VALUES(?,?,?,?,?,?)
 ON CONFLICT(session_id,execution_id,path) DO UPDATE SET entry=excluded.entry,baseline=excluded.baseline,visible=excluded.visible`, session, id, w.Path, raw, []byte(e.Baseline), e.Visible())
	return err
}

const unverifiedWrites = `SELECT 1 FROM tool_invocations WHERE session_id=? AND execution_id=? AND name IN ('edit_file','write_file') AND status <> 'completed'`

func finishTaskChanges(ctx context.Context, tx *sql.Tx, session, id string) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM task_changes WHERE session_id=? AND execution_id=? AND visible=0 AND path<>''", session, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE task_changes SET baseline=NULL WHERE session_id=? AND execution_id=?", session, id); err != nil {
		return err
	}
	// Empty path is reserved for an unverified outcome. Never infer a file
	// change from the arguments of a crashed or manually resolved invocation.
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO task_changes(session_id,execution_id,path,visible)
 SELECT ?,?,'',0 WHERE EXISTS (`+unverifiedWrites+")", session, id, session, id)
	return err
}

func (s *Store) TaskChanges(ctx context.Context, session, id, after string, limit int) (taskdiff.Page, error) {
	p := taskdiff.Page{Files: []taskdiff.File{}}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return p, err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `SELECT execution_id,status FROM execution_log WHERE session_id=? AND
 ((?='' AND status<>'queued') OR execution_id=?) ORDER BY seq DESC LIMIT 1`, session, id, id).Scan(&p.ExecutionID, &p.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return p, storage.ErrNotFound
	}
	if err != nil {
		return p, err
	}
	id = p.ExecutionID
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_changes WHERE session_id=? AND execution_id=? AND path='') OR EXISTS(`+unverifiedWrites+")", session, id, session, id).Scan(&p.Unverified); err != nil {
		return p, err
	}
	limit = max(1, min(limit, taskdiff.MaxPage))
	rows, err := tx.QueryContext(ctx, `SELECT entry FROM task_changes WHERE session_id=? AND execution_id=? AND path>? AND visible=1 ORDER BY path LIMIT ?`, session, id, after, limit+1)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(p.Files) == limit {
			p.Next = p.Files[limit-1].Path
			break
		}
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return p, err
		}
		var e taskdiff.Entry
		if err := json.Unmarshal(raw, &e); err != nil {
			return p, err
		}
		p.Files = append(p.Files, e.File)
	}
	return p, rows.Err()
}

// ConfirmedChange reads only terminal, verified evidence without opening a
// writable store. The caller must still verify the filesystem revision.
func ConfirmedChange(ctx context.Context, path, workspace, id, execution, name string) (taskdiff.Entry, error) {
	var entry taskdiff.Entry
	db, err := openDatabase(path, url.Values{"mode": {"ro"}})
	if err != nil {
		return entry, err
	}
	defer db.Close()
	var raw []byte
	var status string
	err = db.QueryRowContext(ctx, `SELECT c.entry,r.status FROM task_changes c
 JOIN sessions s ON s.id=c.session_id
 JOIN turn_results r ON r.session_id=c.session_id AND r.execution_id=c.execution_id
 WHERE s.workspace=? AND c.session_id=? AND c.execution_id=? AND c.path=? AND c.visible=1
 AND NOT EXISTS (SELECT 1 FROM task_changes x WHERE x.session_id=c.session_id AND x.execution_id=c.execution_id AND x.path='')`, workspace, id, execution, name).Scan(&raw, &status)
	if err != nil {
		return entry, err
	}
	if !storage.IsTerminal(status) || json.Unmarshal(raw, &entry) != nil || entry.File.Path != name {
		return entry, errors.New("unverified or nonterminal file change")
	}
	return entry, nil
}

// CheckDiscardable runs under the caller's exclusive lifecycle lock. Never
// remove a working tree needed by a queued, paused or recovering execution.
func CheckDiscardable(ctx context.Context, path string) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	db, err := openReadOnly(path)
	if err != nil {
		return err
	}
	defer db.Close()
	var busy bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM queued_turn_inputs) OR EXISTS(SELECT 1 FROM execution_checkpoints)").Scan(&busy); err != nil {
		return err
	}
	if busy {
		return errors.New("isolated workspace still has pending work")
	}
	return nil
}
