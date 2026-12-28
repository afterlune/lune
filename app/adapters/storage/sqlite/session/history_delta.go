package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/afterlune/lune/app/internal/host/storage"
)

// Checkpoints own only the changed tail. A nonzero first offset borrows
// immutable, complete pages from the session until the turn commits.
// The first owned page commits to the entire borrowed prefix via parent.
type pageSource struct {
	owner, base string
	cut         int
}

func (s pageSource) at(offset int) string {
	if offset < s.cut {
		return s.base
	}
	return s.owner
}

func resolvePages(ctx context.Context, tx *sql.Tx, key string) (pageSource, error) {
	source := pageSource{owner: key}
	if !strings.HasPrefix(key, "t:c:") && !strings.HasPrefix(key, "m:c:") {
		return source, nil
	}
	var parent []byte
	err := tx.QueryRowContext(ctx, "SELECT start,parent FROM history_pages WHERE owner=? ORDER BY start LIMIT 1", key).Scan(&source.cut, &parent)
	if errors.Is(err, sql.ErrNoRows) {
		return source, nil
	}
	if err != nil || source.cut == 0 {
		return source, err
	}
	id := strings.TrimPrefix(key[4:], storage.SessionRunPrefix)
	if storage.SessionRunID(id) != key[4:] || id == "" || source.cut < 0 || source.cut%pageItems != 0 {
		return source, storage.ErrCheckpointConflict
	}
	source.base = key[:2] + sessionHistory(id).key
	var digest []byte
	err = tx.QueryRowContext(ctx, "SELECT digest FROM history_pages WHERE owner=? AND start=? AND end_pos=?", source.base, source.cut-pageItems, source.cut).Scan(&digest)
	if err != nil {
		return source, err
	}
	if !bytes.Equal(digest, parent) {
		return source, storage.ErrCheckpointConflict
	}
	return source, nil
}

type pageBoundary struct {
	digest     []byte
	lastUser   int
	lastOrigin storage.Origin
}

func (s pageSource) boundary(ctx context.Context, tx *sql.Tx, start int) (pageBoundary, error) {
	v := pageBoundary{digest: make([]byte, sha256.Size), lastUser: -1}
	if start == 0 {
		return v, nil
	}
	var origin []byte
	prev := start - pageItems
	err := tx.QueryRowContext(ctx, "SELECT digest,last_user,last_origin FROM history_pages WHERE owner=? AND start=? AND end_pos=?", s.at(prev), prev, start).Scan(&v.digest, &v.lastUser, &origin)
	if err != nil {
		return v, err
	}
	err = json.Unmarshal(origin, &v.lastOrigin)
	return v, err
}

func writeSuffix(ctx context.Context, tx *sql.Tx, key, session string, prefix storage.HistoryPrefix, raw json.RawMessage, origins []storage.Origin, initial bool) error {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return err
	}
	keep := prefix.Count
	if keep < 0 || items == nil || len(origins) > 0 && origins[0].Start < keep {
		return storage.ErrCheckpointConflict
	}
	source := pageSource{owner: key}
	if initial {
		source.owner = key[:2] + sessionHistory(session).key
	} else {
		var err error
		source, err = resolvePages(ctx, tx, key)
		if err != nil {
			return err
		}
	}
	if keep != 0 {
		var count int
		var digest []byte
		err := tx.QueryRowContext(ctx, "SELECT end_pos,digest FROM history_pages WHERE owner=? ORDER BY start DESC LIMIT 1", source.owner).Scan(&count, &digest)
		if err != nil {
			return err
		}
		if keep > count || (initial || len(prefix.Digest) > 0) && (count != keep || !bytes.Equal(digest, prefix.Digest)) {
			return storage.ErrCheckpointConflict
		}
		if !initial && count == keep && len(items) == 0 && len(origins) == 0 {
			return nil
		}
	}
	start := keep / pageItems * pageItems
	// Even an unchanged stream needs an owned page anchoring its base.
	if keep != 0 && keep == start && len(items) == 0 {
		start -= pageItems
	}
	prev, err := source.boundary(ctx, tx, start)
	if err != nil {
		return err
	}
	if keep > start {
		var body, spans, digest []byte
		err = tx.QueryRowContext(ctx, `SELECT b.body,p.origins,p.digest FROM history_pages p JOIN history_blocks b ON p.block=b.id WHERE p.owner=? AND p.start=?`, source.at(start), start).Scan(&body, &spans, &digest)
		if err != nil {
			return err
		}
		block := sha256.Sum256(body)
		if !bytes.Equal(pageDigest(prev.digest, block[:], spans), digest) {
			return storage.ErrCheckpointConflict
		}
		var head []json.RawMessage
		if err = json.Unmarshal(append(append([]byte{'['}, body...), ']'), &head); err != nil {
			return err
		}
		if keep-start > len(head) {
			return storage.ErrCheckpointConflict
		}
		items = append(head[:keep-start], items...)
		var carried []storage.Origin
		if err = json.Unmarshal(spans, &carried); err != nil {
			return err
		}
		origins = append(carried, origins...)
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM history_pages WHERE owner=? AND start>=?", key, start); err != nil {
		return err
	}
	return writeTail(ctx, tx, key, items, origins, start, prev, nil)
}

func (s *Store) CheckpointIdentity(ctx context.Context, run string) (storage.CheckpointRef, error) {
	ref := storage.CheckpointRef{RunID: run}
	err := s.db.QueryRowContext(ctx, "SELECT execution_id,revision FROM execution_checkpoints WHERE run_id=?", run).Scan(&ref.ExecutionID, &ref.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return ref, storage.ErrCheckpointNotFound
	}
	ref.SessionID = strings.TrimPrefix(run, storage.SessionRunPrefix)
	return ref, err
}

func (s *Store) SaveConversationCheckpoint(ctx context.Context, cp storage.Checkpoint, d storage.ConversationDelta, reply *storage.ResumeInput) error {
	return s.saveCheckpoint(ctx, cp, reply, &d, nil)
}

func validateDelta(cp storage.Checkpoint, d storage.ConversationDelta, reply *storage.ResumeInput) error {
	var envelope struct {
		Revision uint64
		State    struct {
			Run                          string `json:"run_id"`
			Execution                    string `json:"execution_id"`
			Transcript, History, Origins json.RawMessage
		}
	}
	if err := json.Unmarshal(cp.Payload, &envelope); err != nil {
		return err
	}
	state := envelope.State
	if envelope.Revision != cp.Revision || state.Run != cp.RunID || state.Execution != cp.ExecutionID ||
		string(state.Transcript) != "[]" || string(state.History) != "[]" || string(state.Origins) != "null" {
		return storage.ErrCheckpointConflict
	}
	if d.SessionID == "" || cp.RunID != storage.SessionRunID(d.SessionID) || reply != nil && reply.SessionID != d.SessionID {
		return storage.ErrCheckpointConflict
	}
	return nil
}

func storeDelta(ctx context.Context, tx *sql.Tx, cp storage.Checkpoint, d storage.ConversationDelta) error {
	key := checkpointHistory(cp.RunID).key
	if err := writeSuffix(ctx, tx, "t:"+key, d.SessionID, d.Prefix.Transcript, d.Transcript, d.Origins, cp.Revision == 1); err != nil {
		return err
	}
	return writeSuffix(ctx, tx, "m:"+key, d.SessionID, d.Prefix.Context, d.Context, nil, cp.Revision == 1)
}

// Move the checkpoint's owned pages into the session in the receipt
// transaction. Unchanged prefixes never need a new manifest or body.
func promoteConversation(ctx context.Context, tx *sql.Tx, ref storage.CheckpointRef) (bool, error) {
	if err := checkChanged(tx.ExecContext(ctx, `DELETE FROM execution_checkpoints
        WHERE run_id=? AND execution_id=? AND revision=? AND json_extract(CAST(payload AS TEXT),'$.Completed')=1`, ref.RunID, ref.ExecutionID, ref.Revision)); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM resume_inputs WHERE run_id=?", ref.RunID); err != nil {
		return false, err
	}
	target := sessionHistory(ref.SessionID)
	var ends, cuts [2]int
	for i, stream := range []string{"t:", "m:"} {
		src := stream + checkpointHistory(ref.RunID).key
		dst := stream + target.key
		source, err := resolvePages(ctx, tx, src)
		if err != nil {
			return false, err
		}
		cuts[i] = source.cut
		if err = tx.QueryRowContext(ctx, "SELECT end_pos FROM history_pages WHERE owner=? ORDER BY start DESC LIMIT 1", src).Scan(&ends[i]); err != nil {
			return false, err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM history_pages WHERE owner=? AND start>=?", dst, source.cut); err != nil {
			return false, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE history_pages SET owner=? WHERE owner=?", dst, src); err != nil {
			return false, err
		}
	}
	// Only content, not transcript attribution, determines whether the
	// provider needs a separate context.
	if ends[0] != ends[1] {
		return false, nil
	}
	// A null model context means the previous streams were identical.
	// Keep both manifests (shared bodies) so either stream can diverge
	// next turn without rebuilding the other one's prefix.
	start := min(cuts[0], cuts[1])
	if start > 0 {
		var same bool
		if err := tx.QueryRowContext(ctx, `SELECT json_extract(CAST(data AS TEXT),'$.model_context') IS NULL FROM sessions WHERE id=?`, ref.SessionID).Scan(&same); err != nil {
			return false, err
		}
		if !same {
			start = 0
		}
	}
	var different bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM history_pages t LEFT JOIN history_pages m
       ON m.owner=? AND m.start=t.start WHERE t.owner=? AND t.start>=? AND (m.block IS NULL OR t.block<>m.block))`,
		"m:"+target.key, "t:"+target.key, start).Scan(&different)
	return !different, err
}
