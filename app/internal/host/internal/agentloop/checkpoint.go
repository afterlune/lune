package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"sort"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

// A model or tool step always starts from the acknowledged revision.
// Transcript entries are append-only. Compaction and context insertions
// explicitly shorten the reusable model prefix.
func (s *State) markCommitted() {
	s.prefix = storage.ConversationPrefix{
		Transcript: storage.HistoryPrefix{Count: len(s.Transcript.Items)},
		Context:    storage.HistoryPrefix{Count: len(s.History.Items)},
	}
}

// SessionCheckpoints selects the conversation writer only for stores
// that can load full checkpoints and promote their pages on completion.
func SessionCheckpoints(writer Checkpoints, session string) Checkpoints {
	if db, ok := writer.Store.(storage.ConversationStore); ok {
		writer.Write = func(ctx context.Context, record storage.Checkpoint, cp Checkpoint, reply *storage.ResumeInput) error {
			return writeConversation(ctx, db, session, record, cp, reply)
		}
	}
	return writer
}

// writeConversation leaves the live checkpoint intact. Only the serialized
// envelope has empty lists, which the store expands on a complete read.
func writeConversation(ctx context.Context, db storage.ConversationStore, session string, record storage.Checkpoint, cp Checkpoint, reply *storage.ResumeInput) error {
	s := &cp.State
	d := storage.ConversationDelta{SessionID: session, Prefix: s.prefix}
	suffix := func(input *model.ResponseInput, keep int) (json.RawMessage, error) {
		if keep < 0 || keep > len(input.Items) || input.Text != nil || input.Items == nil {
			return nil, errors.New("invalid checkpoint prefix")
		}
		tail, err := json.Marshal(input.Items[keep:])
		input.Items = []model.InputItem{}
		return tail, err
	}
	var err error
	if d.Transcript, err = suffix(&s.Transcript, d.Prefix.Transcript.Count); err != nil {
		return err
	}
	if d.Context, err = suffix(&s.History, d.Prefix.Context.Count); err != nil {
		return err
	}
	start := sort.Search(len(s.Origins), func(i int) bool { return s.Origins[i].Start >= d.Prefix.Transcript.Count })
	d.Origins = s.Origins[start:]
	s.Origins = nil
	record.Payload, err = json.Marshal(cp)
	if err != nil {
		return err
	}
	return db.SaveConversationCheckpoint(ctx, record, d, reply)
}
