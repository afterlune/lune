package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

// The manifest belongs to the snapshot or checkpoint. Bodies are immutable
// and shared by forks, model context and transcript. A short last page may be
// replaced on append. The previous digest commits to the entire prefix.
const pageItems = 128

type historyOwner struct {
	key                          string
	transcript, context, origins string
}

func sessionHistory(id string) historyOwner {
	return historyOwner{"s:" + id, storage.FieldHistory, storage.FieldModelContext, storage.FieldOrigins}
}
func checkpointHistory(id string) historyOwner {
	return historyOwner{"c:" + id, "transcript", "history", "origins"}
}

func (o historyOwner) remove(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM history_pages WHERE owner IN (?,?)", "t:"+o.key, "m:"+o.key)
	return err
}

// Replace individual fields without reordering unrelated JSON keys. Snapshot
// compare-and-swap and explicit edits depend on byte identity.
func replaceFields(raw []byte, values map[string]json.RawMessage) ([]byte, error) {
	if len(values) == 0 {
		return raw, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	var copied int64
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var old json.RawMessage
		if err = dec.Decode(&old); err != nil {
			return nil, err
		}
		if replacement, ok := values[k.(string)]; ok {
			end := dec.InputOffset()
			out.Write(raw[copied : end-int64(len(old))])
			out.Write(replacement)
			copied = end
		}
	}
	out.Write(raw[copied:])
	return out.Bytes(), nil
}

func pageDigest(previous, block, origins []byte) []byte {
	h := sha256.New()
	h.Write(previous)
	h.Write(block)
	h.Write(origins)
	return h.Sum(nil)
}

func (o historyOwner) pack(ctx context.Context, tx *sql.Tx, raw []byte) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	changes, err := o.packFields(ctx, tx, fields)
	if err != nil {
		return nil, err
	}
	return replaceFields(raw, changes)
}

func (o historyOwner) packFields(ctx context.Context, tx *sql.Tx, fields map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	var origins []storage.Origin
	if b := fields[o.origins]; len(b) > 0 {
		if err := json.Unmarshal(b, &origins); err != nil {
			return nil, err
		}
	}
	changes := map[string]json.RawMessage{}
	for _, field := range []string{o.transcript, o.context} {
		key := "m:" + o.key
		var spans []storage.Origin
		if field == o.transcript {
			key = "t:" + o.key
			spans = origins
		}
		data := fields[field]
		var items []json.RawMessage
		if len(data) > 0 && data[0] == '[' {
			if err := json.Unmarshal(data, &items); err != nil {
				return nil, err
			}
		}
		if err := writePages(ctx, tx, key, items, spans); err != nil {
			return nil, err
		}
		if len(items) > 0 {
			changes[field] = json.RawMessage("[]")
			if len(spans) > 0 {
				changes[o.origins] = json.RawMessage("[]")
			}
		}
	}
	return changes, nil
}

type page struct {
	digest   []byte
	lastUser int
}

func writePages(ctx context.Context, tx *sql.Tx, key string, items []json.RawMessage, spans []storage.Origin) error {
	// Read the small manifest once. Unchanged pages require no write or
	// message decoding, including turns that span many full pages.
	pages := map[int]page{}
	if len(items) > 0 {
		rows, err := tx.QueryContext(ctx, "SELECT start,digest,last_user FROM history_pages WHERE owner=?", key)
		if err != nil {
			return err
		}
		for rows.Next() {
			var start int
			var p page
			if err := rows.Scan(&start, &p.digest, &p.lastUser); err != nil {
				rows.Close()
				return err
			}
			pages[start] = p
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	return writeTail(ctx, tx, key, items, spans, 0, pageBoundary{digest: make([]byte, sha256.Size), lastUser: -1}, pages)
}

func writeTail(ctx context.Context, tx *sql.Tx, key string, items []json.RawMessage, spans []storage.Origin, offset int, prev pageBoundary, pages map[int]page) error {
	previous, lastUser, lastOrigin := prev.digest, prev.lastUser, prev.lastOrigin
	total := offset + len(items)
	for start := offset; start < total; start += pageItems {
		end := min(start+pageItems, total)
		var pageOrigins []storage.Origin
		for len(spans) > 0 && spans[0].Start < end {
			span := spans[0]
			if span.Start < lastOrigin.Start+lastOrigin.Count || span.Start < start || span.Count <= 0 || span.Start > total-span.Count {
				return errors.New("invalid transcript origin")
			}
			lastOrigin = span
			pageOrigins = append(pageOrigins, span)
			spans = spans[1:]
		}
		origins, err := json.Marshal(pageOrigins)
		if err != nil {
			return err
		}
		body := joinItems(items[start-offset : end-offset])
		block := sha256.Sum256(body)
		digest := pageDigest(previous, block[:], origins)
		old, exists := pages[start]
		if exists && bytes.Equal(old.digest, digest) {
			previous = digest
			lastUser = old.lastUser
			continue
		}
		for i := end - 1; i >= start && key[0] == 't'; i-- {
			var msg struct{ Type, Role string }
			if json.Unmarshal(items[i-offset], &msg) == nil && msg.Type == "message" && msg.Role == "user" {
				lastUser = i
				break
			}
		}
		if exists {
			if _, err = tx.ExecContext(ctx, "DELETE FROM history_pages WHERE owner=? AND start=?", key, start); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO history_blocks(id,body) VALUES(?,?)", block[:], body); err != nil {
			return err
		}
		last, err := json.Marshal(lastOrigin)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO history_pages(owner,start,end_pos,block,origins,parent,digest,last_user,last_origin) VALUES(?,?,?,?,?,?,?,?,?)", key, start, end, block[:], origins, previous, digest, lastUser, last); err != nil {
			return err
		}
		previous = digest
	}
	if len(spans) != 0 {
		return errors.New("origin outside transcript")
	}
	if pages == nil { // writeSuffix already removed the replaced range.
		return nil
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM history_pages WHERE owner=? AND start>=?", key, total)
	return err
}

func readPages(ctx context.Context, tx *sql.Tx, source pageSource, start int, ref *storage.HistoryPrefix) (json.RawMessage, []storage.Origin, error) {
	const selectPages = `SELECT p.start,p.end_pos,b.body,p.origins,p.digest,p.parent FROM history_pages p JOIN history_blocks b ON b.id=p.block WHERE p.owner=? AND p.start>=?`
	query, args := selectPages, []any{source.owner, start}
	if start < source.cut {
		query += " UNION ALL " + selectPages + " AND p.start<?"
		args = append(args, source.base, start, source.cut)
	}
	boundary, err := source.boundary(ctx, tx, start)
	if err != nil {
		return nil, nil, err
	}
	previous := boundary.digest
	rows, err := tx.QueryContext(ctx, query+" ORDER BY 1", args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var data bytes.Buffer
	var origins []storage.Origin
	for rows.Next() {
		var offset, end int
		var body, raw, digest, parent []byte
		if err = rows.Scan(&offset, &end, &body, &raw, &digest, &parent); err != nil {
			return nil, nil, err
		}
		if offset != start {
			return nil, nil, fmt.Errorf("history gap at %d", start)
		}
		block := sha256.Sum256(body)
		if end <= start || end > start+pageItems || !bytes.Equal(parent, previous) || !bytes.Equal(pageDigest(parent, block[:], raw), digest) {
			return nil, nil, storage.ErrCheckpointConflict
		}
		previous = digest
		if data.Len() == 0 {
			data.WriteByte('[')
		} else {
			data.WriteByte(',')
		}
		data.Write(body)
		var page []storage.Origin
		if err = json.Unmarshal(raw, &page); err != nil {
			return nil, nil, err
		}
		origins = append(origins, page...)
		if ref != nil {
			ref.Count = end
			ref.Digest = digest
		}
		start = end
	}
	if err = rows.Err(); err != nil {
		return nil, nil, err
	}
	if data.Len() == 0 {
		return nil, nil, nil
	}
	data.WriteByte(']')
	return data.Bytes(), origins, nil
}

func (o historyOwner) unpack(ctx context.Context, tx *sql.Tx, raw []byte) ([]byte, error) {
	return o.expand(ctx, tx, raw, nil)
}
func (o historyOwner) expand(ctx context.Context, tx *sql.Tx, raw []byte, base *storage.ConversationPrefix) ([]byte, error) {
	changes := map[string]json.RawMessage{}
	for _, field := range []string{o.transcript, o.context} {
		key := "m:" + o.key
		if field == o.transcript {
			key = "t:" + o.key
		}
		var ref *storage.HistoryPrefix
		if base != nil {
			ref = &base.Context
			if field == o.transcript {
				ref = &base.Transcript
			}
		}
		if field == storage.FieldModelContext {
			var header struct {
				ModelContext json.RawMessage `json:"model_context"`
			}
			if err := json.Unmarshal(raw, &header); err != nil {
				return nil, err
			}
			if len(header.ModelContext) == 0 || string(header.ModelContext) == "null" {
				if ref != nil {
					err := tx.QueryRowContext(ctx, "SELECT end_pos,digest FROM history_pages WHERE owner=? ORDER BY start DESC LIMIT 1", key).Scan(&ref.Count, &ref.Digest)
					if err != nil && !errors.Is(err, sql.ErrNoRows) {
						return nil, err
					}
				}
				continue
			}
		}
		source, err := resolvePages(ctx, tx, key)
		if err != nil {
			return nil, err
		}
		b, spans, err := readPages(ctx, tx, source, 0, ref)
		if err != nil {
			return nil, err
		}
		if b != nil {
			changes[field] = b
		}
		if len(spans) > 0 {
			changes[o.origins], err = json.Marshal(spans)
			if err != nil {
				return nil, err
			}
		}
	}
	return replaceFields(raw, changes)
}

func packConversation(ctx context.Context, tx *sql.Tx, id string, history, origins, modelContext []byte) ([]byte, []byte, []byte, error) {
	o := sessionHistory(id)
	var fields = map[string]json.RawMessage{o.transcript: history, o.origins: origins, o.context: modelContext}
	for k, v := range fields {
		if v == nil {
			fields[k] = json.RawMessage("null")
		} else {
			fields[k] = bytes.TrimSpace(v)
		}
	}
	changes, err := o.packFields(ctx, tx, fields)
	if err != nil {
		return nil, nil, nil, err
	}
	for k, v := range changes {
		fields[k] = v
	}
	return fields[o.transcript], fields[o.origins], fields[o.context], nil
}

func joinItems(items []json.RawMessage) []byte {
	var b bytes.Buffer
	size := len(items)
	for _, item := range items {
		size += len(item)
	}
	b.Grow(size)
	for i, item := range items {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(item)
	}
	return b.Bytes()
}

// Checkpoints are opaque to SQLite except for the host's State history fields.
// Records supplied by other kernel consumers need not carry an agent state.
func transformCheckpoint(ctx context.Context, tx *sql.Tx, cp *storage.Checkpoint, save bool) error {
	var envelope struct{ State json.RawMessage }
	o := checkpointHistory(cp.RunID)
	if json.Unmarshal(cp.Payload, &envelope) != nil || len(envelope.State) == 0 || envelope.State[0] != '{' {
		if save {
			return o.remove(ctx, tx)
		}
		return nil
	}
	transform := o.unpack
	if save {
		transform = o.pack
	}
	state, err := transform(ctx, tx, envelope.State)
	if err != nil {
		return err
	}
	if bytes.Equal(state, envelope.State) {
		return nil
	}
	cp.Payload, err = replaceFields(cp.Payload, map[string]json.RawMessage{"State": state})
	return err
}

// execution reads the model stream and only the end of the transcript.
// Inline histories and sessions with no separate context use a full read.
func (o historyOwner) execution(ctx context.Context, tx *sql.Tx, raw []byte, base *storage.ConversationPrefix) ([]byte, error) {
	fallback := func() ([]byte, error) {
		if o.transcript == storage.FieldHistory {
			return o.expand(ctx, tx, raw, base)
		}
		return o.unpack(ctx, tx, raw)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if string(fields[o.transcript]) != "[]" || string(fields[o.context]) != "[]" {
		return fallback()
	}
	model, err := resolvePages(ctx, tx, "m:"+o.key)
	if err != nil {
		return nil, err
	}
	data, _, err := readPages(ctx, tx, model, 0, &base.Context)
	if err != nil {
		return nil, err
	}
	if data == nil {
		return fallback()
	}
	source, err := resolvePages(ctx, tx, "t:"+o.key)
	if err != nil {
		return nil, err
	}
	var start int
	var parent, block, origins []byte
	ref := &base.Transcript
	err = tx.QueryRowContext(ctx, "SELECT start,end_pos,parent,block,origins,digest FROM history_pages WHERE owner=? ORDER BY start DESC LIMIT 1", source.owner).Scan(&start, &ref.Count, &parent, &block, &origins, &ref.Digest)
	if errors.Is(err, sql.ErrNoRows) {
		return fallback()
	}
	if err != nil {
		return nil, err
	}
	prev, err := source.boundary(ctx, tx, start)
	if err != nil {
		return nil, err
	}
	if start%pageItems != 0 || start >= ref.Count || ref.Count > start+pageItems || !bytes.Equal(prev.digest, parent) || !bytes.Equal(pageDigest(parent, block, origins), ref.Digest) {
		return nil, storage.ErrCheckpointConflict
	}
	transcript := json.RawMessage("[]")
	if o.transcript == storage.FieldHistory {
		transcript = json.RawMessage("null")
	}
	return replaceFields(raw, map[string]json.RawMessage{o.transcript: transcript, o.context: data})
}

// ForkTranscript materializes the return value once for callers of ForkSession.
// The database only copies page references. The model context, usage and
// grants are never selected from the source row.
func (s *Store) ForkTranscript(ctx context.Context, id string, version time.Time, target storage.Snapshot) (json.RawMessage, []storage.Origin, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	var matches bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions WHERE id=? AND workspace=? AND updated_at=?)", id, target.Workspace, version.UnixNano()).Scan(&matches); err != nil {
		return nil, nil, err
	}
	if !matches || id == target.ID {
		return nil, nil, storage.ErrCheckpointConflict
	}
	source := "t:" + sessionHistory(id).key
	data, origins, err := readPages(ctx, tx, pageSource{owner: source}, 0, nil)
	if err != nil {
		return nil, nil, err
	}
	if data == nil {
		data = json.RawMessage("[]")
	}
	if err := insertSession(ctx, tx, target); err != nil {
		return nil, nil, err
	}
	if len(origins) != 0 {
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET data=CAST(json_set(data,'$."+storage.FieldOrigins+"',json('[]')) AS BLOB) WHERE id=?", target.ID); err != nil {
			return nil, nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO history_pages(owner,start,end_pos,block,origins,parent,digest,last_user,last_origin)
 SELECT ?,start,end_pos,block,origins,parent,digest,last_user,last_origin FROM history_pages WHERE owner=?`, "t:"+sessionHistory(target.ID).key, source); err != nil {
		return nil, nil, err
	}
	return data, origins, tx.Commit()
}
