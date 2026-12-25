package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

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
	return replaceFields(raw, changes)
}

func writePages(ctx context.Context, tx *sql.Tx, key string, items []json.RawMessage, spans []storage.Origin) error {
	previous := make([]byte, sha256.Size)
	lastUser := -1
	var lastOrigin storage.Origin
	for start := 0; start < len(items); start += pageItems {
		end := min(start+pageItems, len(items))
		var pageOrigins []storage.Origin
		for len(spans) > 0 && spans[0].Start < end {
			span := spans[0]
			if span.Start < lastOrigin.Start+lastOrigin.Count || span.Start < start || span.Count <= 0 || span.Start > len(items)-span.Count {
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
		for i := end - 1; i >= start && key[0] == 't'; i-- {
			var msg struct{ Type, Role string }
			if json.Unmarshal(items[i], &msg) == nil && msg.Type == "message" && msg.Role == "user" {
				lastUser = i
				break
			}
		}
		body := joinItems(items[start:end])
		block := sha256.Sum256(body)
		digest := pageDigest(previous, block[:], origins)
		var old []byte
		err = tx.QueryRowContext(ctx, "SELECT digest FROM history_pages WHERE owner=? AND start=?", key, start).Scan(&old)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if !bytes.Equal(old, digest) {
			if len(old) > 0 {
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
		}
		previous = digest
	}
	if len(spans) != 0 {
		return errors.New("origin outside transcript")
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM history_pages WHERE owner=? AND start>=?", key, len(items))
	return err
}

func readPages(ctx context.Context, tx *sql.Tx, key string, start int) (json.RawMessage, []storage.Origin, error) {
	rows, err := tx.QueryContext(ctx, `SELECT p.start,p.end_pos,b.body,p.origins FROM history_pages p JOIN history_blocks b ON b.id=p.block
 WHERE p.owner=? AND p.start>=? ORDER BY p.start`, key, start)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var data bytes.Buffer
	var origins []storage.Origin
	for rows.Next() {
		var offset, end int
		var body, raw []byte
		if err = rows.Scan(&offset, &end, &body, &raw); err != nil {
			return nil, nil, err
		}
		if offset != start {
			return nil, nil, fmt.Errorf("history gap at %d", start)
		}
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
	changes := map[string]json.RawMessage{}
	for _, field := range []string{o.transcript, o.context} {
		key := "m:" + o.key
		if field == o.transcript {
			key = "t:" + o.key
		}
		b, spans, err := readPages(ctx, tx, key, 0)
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
	b, err := json.Marshal(fields)
	if err != nil {
		return nil, nil, nil, err
	}
	b, err = o.pack(ctx, tx, b)
	if err != nil {
		return nil, nil, nil, err
	}
	if err = json.Unmarshal(b, &fields); err != nil {
		return nil, nil, nil, err
	}
	return fields[o.transcript], fields[o.origins], fields[o.context], nil
}

func joinItems(items []json.RawMessage) []byte {
	var b bytes.Buffer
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
