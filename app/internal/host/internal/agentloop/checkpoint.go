package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"sort"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

func (s State) TranscriptCount() int { return s.transcriptBase.Count + len(s.Transcript.Items) }

// A model or tool step always starts from the acknowledged revision.
// Transcript entries are append-only. Compaction and context insertions
// explicitly shorten the reusable model prefix.
func (s *State) markCommitted() {
	s.prefix = storage.ConversationPrefix{
		Transcript: storage.HistoryPrefix{Count: s.TranscriptCount()},
		Context:    storage.HistoryPrefix{Count: len(s.History.Items)},
	}
	if len(s.Transcript.Items) == 0 {
		s.prefix.Transcript = s.transcriptBase
	}
}

type ToolAnswer struct {
	InvocationID string
	Call         model.OutputFunctionCall
	Wait         PendingExternalWait
	Receipt      ToolReceipt
}

type CommitAnswer func(context.Context, storage.Checkpoint, *storage.ConversationDelta, storage.ResumeInput, ToolAnswer) error

// SessionCheckpoints keeps answer consumption, tool settlement and history
// advancement on one conditional write. Finalization waits have no call.
func SessionCheckpoints(writer Checkpoints, session string, finish CommitAnswer) Checkpoints {
	db, paged := writer.Store.(storage.ConversationStore)
	writer.Write = func(ctx context.Context, record storage.Checkpoint, cp Checkpoint, reply *storage.ResumeInput) error {
		var d *storage.ConversationDelta
		var err error
		if paged {
			d, err = packConversation(session, &record, cp)
		} else {
			record.Payload, err = json.Marshal(cp)
		}
		if err != nil {
			return err
		}
		if w := cp.State.PendingExternalWait; reply != nil && w != nil && w.Tool != "" {
			i := cp.State.PendingIndex
			r, found := cp.State.PendingReceipts[i]
			if finish == nil || !found || r.CallID != w.CallID || !cp.State.matchesExternalWait(w.WaitID) {
				return storage.ErrCheckpointConflict
			}
			id := toolInvocationID(cp.State, i, cp.State.PendingCalls[i])
			if id != w.ToolInvocationID {
				return storage.ErrCheckpointConflict
			}
			return finish(ctx, record, d, *reply, ToolAnswer{InvocationID: id, Call: cp.State.PendingCalls[i], Wait: *w, Receipt: r})
		}
		if paged {
			return db.SaveConversationCheckpoint(ctx, record, *d, reply)
		}
		return writer.Store.SaveCheckpoint(ctx, record, reply)
	}
	return writer
}

// Only the serialized envelope has empty lists. The live checkpoint stays intact.
func packConversation(session string, record *storage.Checkpoint, cp Checkpoint) (*storage.ConversationDelta, error) {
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
	if d.Transcript, err = suffix(&s.Transcript, d.Prefix.Transcript.Count-s.transcriptBase.Count); err != nil {
		return nil, err
	}
	if d.Context, err = suffix(&s.History, d.Prefix.Context.Count); err != nil {
		return nil, err
	}
	start := sort.Search(len(s.Origins), func(i int) bool { return s.Origins[i].Start >= d.Prefix.Transcript.Count })
	d.Origins = s.Origins[start:]
	s.Origins = nil
	record.Payload, err = json.Marshal(cp)
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// One reader belongs to one loop drive. Restore runs after the kernel
// validates the loaded execution ID and revision and before any reply commit.
type executionReader struct {
	storage.CheckpointStore
	db   storage.ConversationStore
	base storage.HistoryPrefix
}

func (r *executionReader) LoadCheckpoint(ctx context.Context, id string) (storage.Checkpoint, error) {
	cp, base, err := r.db.ExecutionCheckpoint(ctx, id)
	r.base = base
	return cp, err
}

func (r *executionReader) restore(s *State) {
	if r != nil && r.base.Count != 0 {
		s.transcriptBase = r.base
		s.Transcript.Items = []model.InputItem{}
	}
}

// LoadExecution reads a terminal snapshot for promotion, without loading
// immutable transcript pages into the loop.
func LoadExecution(ctx context.Context, store Checkpoints, id string) (Checkpoint, error) {
	db, ok := store.Store.(storage.ConversationStore)
	if !ok {
		return store.Load(ctx, id)
	}
	reader := &executionReader{CheckpointStore: store.Store, db: db}
	store.Store = reader
	cp, err := store.Load(ctx, id)
	reader.restore(&cp.State)
	return cp, err
}
