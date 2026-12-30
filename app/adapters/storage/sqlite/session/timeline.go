package session

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func timelineToken(id string, n int, digest []byte) string {
	return fmt.Sprintf("%d.%x", n, sha256.Sum256(append([]byte(id), digest...)))
}

// Verify a complete prior view from the last block of its prefix. This also
// works across reconnects and when a checkpoint becomes a committed turn.
func verifiedPrefix(ctx context.Context, tx *sql.Tx, id string, source pageSource, token string, total int) (int, error) {
	count, _, _ := strings.Cut(token, ".")
	n, err := strconv.Atoi(count)
	if err != nil || n <= 0 || n > total {
		return 0, nil
	}
	start := (n - 1) / pageItems * pageItems
	var digest, parent, body, spans []byte
	var end int
	err = tx.QueryRowContext(ctx, `SELECT p.end_pos,p.digest,p.parent,b.body,p.origins
 FROM history_pages p JOIN history_blocks b ON p.block=b.id WHERE p.owner=? AND p.start=?`, source.at(start), start).Scan(&end, &digest, &parent, &body, &spans)
	if err != nil {
		return 0, err
	}
	if n != end {
		var items []json.RawMessage
		if err = json.Unmarshal(append(append([]byte{'['}, body...), ']'), &items); err != nil {
			return 0, err
		}
		if n-start > len(items) {
			return 0, fmt.Errorf("invalid history page at %d", start)
		}
		block := sha256.Sum256(joinItems(items[:n-start]))
		var origins, keep []storage.Origin
		if err = json.Unmarshal(spans, &origins); err != nil {
			return 0, err
		}
		for _, o := range origins {
			if o.Start < n {
				keep = append(keep, o)
			}
		}
		spans, err = json.Marshal(keep)
		if err != nil {
			return 0, err
		}
		digest = pageDigest(parent, block[:], spans)
	}
	if timelineToken(id, n, digest) != token {
		return 0, nil
	}
	return n, nil
}

func readTimeline(ctx context.Context, tx *sql.Tx, id string, o historyOwner, q storage.ViewQuery) (*storage.TimelineSlice, error) {
	key := "t:" + o.key
	source, err := resolvePages(ctx, tx, key)
	if err != nil {
		return nil, err
	}
	var total int
	var digest, tail []byte
	err = tx.QueryRowContext(ctx, "SELECT end_pos,digest,last_origin FROM history_pages WHERE owner=? ORDER BY start DESC LIMIT 1", key).Scan(&total, &digest, &tail)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v := &storage.TimelineSlice{Revision: timelineToken(id, total, digest)}
	if err = json.Unmarshal(tail, &v.LastOrigin); err != nil {
		return nil, err
	}
	if q.MetadataOnly || q.Since == v.Revision {
		v.Start = total
		return v, nil
	}
	n, err := verifiedPrefix(ctx, tx, id, source, q.Since, total)
	if err != nil {
		return nil, err
	}
	n = max(n, q.Offset)
	if n > total {
		// Let RPC compare the new revision before validating its page offset.
		// A rewind between pages must trigger a fresh load on the client.
		v.Start = total
		return v, nil
	}
	// Tool results may link back to calls and convert earlier assistant text
	// to narration. Reproject from a user boundary within the affected turn.
	block := n / pageItems * pageItems
	var last int
	if block > 0 {
		if err = tx.QueryRowContext(ctx, "SELECT last_user FROM history_pages WHERE owner=? AND start=?", source.at(block-pageItems), block-pageItems).Scan(&last); err != nil {
			return nil, err
		}
	}
	read := func(from int) error {
		data, spans, err := readPages(ctx, tx, source, from, nil)
		if err != nil {
			return err
		}
		v.Origins = spans
		v.Items = nil
		if len(data) > 0 {
			return json.Unmarshal(data, &v.Items)
		}
		return nil
	}
	if err = read(block); err != nil {
		return nil, err
	}
	if len(v.Items)+block != total {
		return nil, fmt.Errorf("incomplete transcript")
	}
	start := max(0, last)
	for i := min(n, total-1); i >= block; i-- {
		var msg struct{ Role, Type string }
		if json.Unmarshal(v.Items[i-block], &msg) == nil && msg.Type == "message" && msg.Role == "user" {
			start = i
			break
		}
	}
	if start < block {
		block = start / pageItems * pageItems
		if err = read(block); err != nil {
			return nil, err
		}
	}
	if block > 0 {
		var carry storage.Origin
		if err = tx.QueryRowContext(ctx, "SELECT last_origin FROM history_pages WHERE owner=? AND start=?", source.at(block-pageItems), block-pageItems).Scan(&tail); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(tail, &carry); err != nil {
			return nil, err
		}
		if carry.Start+carry.Count > block {
			v.Origins = append([]storage.Origin{carry}, v.Origins...)
		}
	}
	v.Start = start
	v.Items = v.Items[start-block:]
	return v, nil
}

// Only the committed manifest supplies proof. Read recent pages first so a
// lookup near the end of a long session can finish after a single page.
func (s *Store) VisitTranscriptInvocations(ctx context.Context, id, workspace string, visit func(execution, invocation string) bool) error {
	rows, err := s.db.QueryContext(ctx, `SELECT origins FROM history_pages
		WHERE owner=? AND EXISTS (SELECT 1 FROM sessions WHERE id=? AND workspace=?)
		ORDER BY start DESC`, "t:"+sessionHistory(id).key, id, workspace)
	if err != nil {
		return err
	}
	defer rows.Close()
	var spans []struct {
		ExecutionID  string `json:"executionId"`
		InvocationID string `json:"invocationId"`
		Count        int    `json:"count"`
	}
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return err
		}
		// invocationId is optional. Do not inherit values from the last page.
		clear(spans)
		if err := json.Unmarshal(data, &spans); err != nil {
			return err
		}
		for i := len(spans) - 1; i >= 0; i-- {
			s := spans[i]
			if s.InvocationID != "" && s.Count > 0 && !visit(s.ExecutionID, s.InvocationID) {
				return ctx.Err()
			}
		}
	}
	return rows.Err()
}
