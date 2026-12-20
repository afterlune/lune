package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/afterlune/lune/core/storage"
	graph "github.com/afterlune/luneGraph"
	"github.com/afterlune/luneGraph/checkpoint"
	"github.com/jackc/pgx/v5"
)

type graphInvocationMetadata struct {
	ID           string                 `json:"ID"`
	CallID       string                 `json:"CallID"`
	Node         string                 `json:"Node"`
	Status       graph.InvocationStatus `json:"Status"`
	GroupID      string                 `json:"GroupID,omitempty"`
	ChildGroupID string                 `json:"ChildGroupID,omitempty"`
	BranchIndex  int                    `json:"BranchIndex,omitempty"`
	Continuation string                 `json:"Continuation,omitempty"`
	Attempt      int                    `json:"Attempt,omitempty"`
	WakeAt       time.Time              `json:"WakeAt,omitempty"`
}

func toGraphMetadata(v graph.Invocation[json.RawMessage]) graphInvocationMetadata {
	return graphInvocationMetadata{
		ID:           v.ID,
		CallID:       v.CallID,
		Node:         v.Node,
		Status:       v.Status,
		GroupID:      v.GroupID,
		ChildGroupID: v.ChildGroupID,
		BranchIndex:  v.BranchIndex,
		Continuation: v.Continuation,
		Attempt:      v.Attempt,
		WakeAt:       v.WakeAt,
	}
}

func normalizeGraphState(raw json.RawMessage) ([]byte, error) {
	if len(raw) == 0 {
		return []byte("null"), nil
	}
	if !json.Valid(raw) {
		return nil, errors.New("graph checkpoint state must be valid JSON")
	}
	return append([]byte(nil), raw...), nil
}

type encodedGraphChange struct {
	header      []byte
	final       []byte
	invocations []struct {
		id       string
		metadata []byte
		state    []byte
	}
	groups []struct {
		id      string
		payload []byte
	}
}

func encodeGraphChange(c graph.Change[json.RawMessage]) (encodedGraphChange, error) {
	var out encodedGraphChange
	var err error
	out.header, err = json.Marshal(c.Header)
	if err != nil {
		return out, err
	}
	if c.Final != nil {
		out.final, err = normalizeGraphState(*c.Final)
		if err != nil {
			return out, err
		}
	}
	for _, v := range c.UpsertInvocations {
		meta, err := json.Marshal(toGraphMetadata(v))
		if err != nil {
			return out, err
		}
		state, err := normalizeGraphState(v.State)
		if err != nil {
			return out, err
		}
		out.invocations = append(out.invocations, struct {
			id       string
			metadata []byte
			state    []byte
		}{id: v.ID, metadata: meta, state: state})
	}
	for _, g := range c.UpsertGroups {
		data, err := json.Marshal(g)
		if err != nil {
			return out, err
		}
		out.groups = append(out.groups, struct {
			id      string
			payload []byte
		}{id: g.ID, payload: data})
	}
	return out, nil
}

// GraphStore implements storage.GraphStore using the same PostgreSQL pool and
// session_leases fencing table as Store.
type GraphStore struct {
	store *Store
}

var _ storage.GraphStore = (*GraphStore)(nil)

// GraphStore returns a storage.GraphStore backed by this PostgreSQL Store.
func (s *Store) GraphStore() *GraphStore {
	if s == nil {
		return nil
	}
	return &GraphStore{store: s}
}

// Close is a no-op because the underlying pool lifecycle is owned by Store.
func (*GraphStore) Close() error { return nil }

// Create stores revision 1 of a checkpoint while enforcing any session lease epoch.
func (g *GraphStore) Create(ctx context.Context, value graph.Checkpoint[json.RawMessage]) error {
	if g == nil || g.store == nil || g.store.pool == nil || ctx == nil {
		return errors.New("postgres graph store and context are required")
	}
	s := g.store
	if err := checkpoint.ValidateCheckpointHeader(value); err != nil {
		return err
	}
	if value.Revision != 1 {
		return graph.ErrInvalidCheckpoint
	}
	if err := checkpoint.ValidateChange(0, value.Change()); err != nil {
		return err
	}
	change := value.Change()
	encoded, err := encodeGraphChange(change)
	if err != nil {
		return err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if err := checkLeaseFenceTx(ctx, tx, sessionIDFromRunID(value.RunID)); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO graph_checkpoints (run_id, machine_id, revision, payload, final)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (run_id) DO NOTHING
	`, value.RunID, value.DefinitionID, "1", encoded.header, encoded.final)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return graph.ErrConflict
	}
	if err := writeGraphRecordsTx(ctx, tx, change, encoded); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Commit advances an existing checkpoint from expected to expected+1 in one
// fenced database transaction.
func (g *GraphStore) Commit(ctx context.Context, expected uint64, c graph.Change[json.RawMessage]) error {
	if g == nil || g.store == nil || g.store.pool == nil || ctx == nil {
		return errors.New("postgres graph store and context are required")
	}
	s := g.store
	if expected == 0 {
		return graph.ErrInvalidCheckpoint
	}
	if err := checkpoint.ValidateChange(expected, c); err != nil {
		return err
	}
	encoded, err := encodeGraphChange(c)
	if err != nil {
		return err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if err := checkLeaseFenceTx(ctx, tx, sessionIDFromRunID(c.Header.RunID)); err != nil {
		return err
	}
	var oldPayload []byte
	err = tx.QueryRow(ctx, `
		SELECT payload FROM graph_checkpoints
		WHERE run_id = $1 AND revision = $2
		FOR UPDATE
	`, c.Header.RunID, strconv.FormatUint(expected, 10)).Scan(&oldPayload)
	if errors.Is(err, pgx.ErrNoRows) {
		return graph.ErrConflict
	}
	if err != nil {
		return err
	}
	if err := checkGraphFormat(oldPayload); err != nil {
		return err
	}
	var old graph.Header
	if err := json.Unmarshal(oldPayload, &old); err != nil {
		return fmt.Errorf("header: %w", checkpoint.ErrCorrupt)
	}
	if err := checkpoint.ValidateAdvance(old, c); err != nil {
		return err
	}

	tag, err := tx.Exec(ctx, `
		UPDATE graph_checkpoints SET machine_id = $1, revision = $2, payload = $3, final = $4
		WHERE run_id = $5 AND revision = $6
	`, c.Header.DefinitionID, strconv.FormatUint(c.Header.Revision, 10), encoded.header, encoded.final,
		c.Header.RunID, strconv.FormatUint(expected, 10))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return graph.ErrConflict
	}
	if err := writeGraphRecordsTx(ctx, tx, c, encoded); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func writeGraphRecordsTx(ctx context.Context, tx pgx.Tx, c graph.Change[json.RawMessage], encoded encodedGraphChange) error {
	id := c.Header.RunID
	if c.Header.Completed {
		for _, stmt := range []string{
			`DELETE FROM graph_invocations WHERE run_id = $1`,
			`DELETE FROM graph_groups WHERE run_id = $1`,
		} {
			if _, err := tx.Exec(ctx, stmt, id); err != nil {
				return err
			}
		}
		return nil
	}
	for _, child := range c.DeleteInvocations {
		if _, err := tx.Exec(ctx, `DELETE FROM graph_invocations WHERE run_id = $1 AND id = $2`, id, child); err != nil {
			return err
		}
	}
	for _, v := range encoded.invocations {
		if _, err := tx.Exec(ctx, `
			INSERT INTO graph_invocations (run_id, id, metadata, state)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (run_id, id) DO UPDATE SET metadata = EXCLUDED.metadata, state = EXCLUDED.state
		`, id, v.id, v.metadata, v.state); err != nil {
			return err
		}
	}
	for _, group := range c.DeleteGroups {
		if _, err := tx.Exec(ctx, `DELETE FROM graph_groups WHERE run_id = $1 AND id = $2`, id, group); err != nil {
			return err
		}
	}
	for _, g := range encoded.groups {
		if _, err := tx.Exec(ctx, `
			INSERT INTO graph_groups (run_id, id, payload)
			VALUES ($1, $2, $3)
			ON CONFLICT (run_id, id) DO UPDATE SET payload = EXCLUDED.payload
		`, id, g.id, g.payload); err != nil {
			return err
		}
	}
	return nil
}

func decodeGraphHeader(id, machine, revision string, payload []byte) (graph.Header, error) {
	if err := checkGraphFormat(payload); err != nil {
		return graph.Header{}, err
	}
	var header graph.Header
	if err := json.Unmarshal(payload, &header); err != nil {
		return graph.Header{}, fmt.Errorf("header: %w", checkpoint.ErrCorrupt)
	}
	if header.RunID != id || header.DefinitionID != machine || header.Revision == 0 ||
		strconv.FormatUint(header.Revision, 10) != revision || header.FormatVersion != graph.CheckpointFormatVersion {
		return graph.Header{}, checkpoint.ErrCorrupt
	}
	return header, nil
}

func checkGraphFormat(payload []byte) error {
	var storedFormat struct {
		FormatVersion uint32
	}
	if err := json.Unmarshal(payload, &storedFormat); err == nil && storedFormat.FormatVersion != 0 && storedFormat.FormatVersion != graph.CheckpointFormatVersion {
		return fmt.Errorf("%w: stored graph format %d, current format %d", storage.ErrGraphUpgradeRequired, storedFormat.FormatVersion, graph.CheckpointFormatVersion)
	}
	return nil
}

// Load reads a complete checkpoint snapshot in one consistent read-only transaction.
func (g *GraphStore) Load(ctx context.Context, id string) (graph.Checkpoint[json.RawMessage], error) {
	var empty graph.Checkpoint[json.RawMessage]
	if g == nil || g.store == nil || g.store.pool == nil || ctx == nil {
		return empty, errors.New("postgres graph store and context are required")
	}
	s := g.store
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return empty, err
	}
	defer tx.Rollback(ctx)

	var machine, revision string
	var payload, final []byte
	err = tx.QueryRow(ctx, `
		SELECT machine_id, revision, payload, final FROM graph_checkpoints WHERE run_id = $1
	`, id).Scan(&machine, &revision, &payload, &final)
	if errors.Is(err, pgx.ErrNoRows) {
		return empty, checkpoint.ErrNotFound
	}
	if err != nil {
		return empty, err
	}
	header, err := decodeGraphHeader(id, machine, revision, payload)
	if err != nil {
		return empty, err
	}
	cp := (graph.Change[json.RawMessage]{Header: header}).Checkpoint()
	if final != nil {
		finalCopy := append(json.RawMessage(nil), final...)
		cp.Final = &finalCopy
	}

	rows, err := tx.Query(ctx, `SELECT id, metadata, state FROM graph_invocations WHERE run_id = $1 ORDER BY id`, id)
	if err != nil {
		return empty, err
	}
	for rows.Next() {
		var key string
		var metaBytes, stateBytes []byte
		if err := rows.Scan(&key, &metaBytes, &stateBytes); err != nil {
			rows.Close()
			return empty, err
		}
		var m graphInvocationMetadata
		if err := json.Unmarshal(metaBytes, &m); err != nil || m.ID != key {
			rows.Close()
			return empty, checkpoint.ErrCorrupt
		}
		cp.Invocations = append(cp.Invocations, graph.Invocation[json.RawMessage]{
			ID:           m.ID,
			CallID:       m.CallID,
			Node:         m.Node,
			State:        append(json.RawMessage(nil), stateBytes...),
			Status:       m.Status,
			GroupID:      m.GroupID,
			ChildGroupID: m.ChildGroupID,
			BranchIndex:  m.BranchIndex,
			Continuation: m.Continuation,
			Attempt:      m.Attempt,
			WakeAt:       m.WakeAt,
		})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return empty, err
	}

	rows, err = tx.Query(ctx, `SELECT id, payload FROM graph_groups WHERE run_id = $1 ORDER BY id`, id)
	if err != nil {
		return empty, err
	}
	for rows.Next() {
		var key string
		var data []byte
		if err := rows.Scan(&key, &data); err != nil {
			rows.Close()
			return empty, err
		}
		var g graph.ActivationGroup
		if err := json.Unmarshal(data, &g); err != nil || g.ID != key {
			rows.Close()
			return empty, checkpoint.ErrCorrupt
		}
		cp.Groups = append(cp.Groups, g)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return empty, err
	}
	if err := tx.Commit(ctx); err != nil {
		return empty, err
	}
	return cp, nil
}

// LoadHeader reads only the checkpoint header.
func (g *GraphStore) LoadHeader(ctx context.Context, id string) (graph.Header, error) {
	var empty graph.Header
	if g == nil || g.store == nil || g.store.pool == nil || ctx == nil {
		return empty, errors.New("postgres graph store and context are required")
	}
	s := g.store
	var machine, revision string
	var payload []byte
	err := s.pool.QueryRow(ctx, `SELECT machine_id, revision, payload FROM graph_checkpoints WHERE run_id = $1`, id).
		Scan(&machine, &revision, &payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return empty, checkpoint.ErrNotFound
	}
	if err != nil {
		return empty, err
	}
	return decodeGraphHeader(id, machine, revision, payload)
}

// Delete removes a checkpoint and its invocation/group rows.
func (g *GraphStore) Delete(ctx context.Context, id string) error {
	if g == nil || g.store == nil || g.store.pool == nil || ctx == nil {
		return errors.New("postgres graph store and context are required")
	}
	s := g.store
	if id == "" {
		return errors.New("invalid run ID")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := checkLeaseFenceTx(ctx, tx, sessionIDFromRunID(id)); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM graph_checkpoints WHERE run_id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return checkpoint.ErrNotFound
	}
	return tx.Commit(ctx)
}
