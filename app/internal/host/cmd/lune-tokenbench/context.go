package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"log/slog"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/cachewire"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// Offline replay measures the portable request before any provider adapter.
// Counts use JSON bytes. Tool results and additions are subsets of input.
// Duplicate outputs count only repeats within one request, excluding call IDs.
type replayContext struct {
	RecoveredRead    bool     `json:"recoveredRead,omitempty"`
	Turn             int      `json:"turn"`
	Summary          bool     `json:"summary,omitempty"`
	RequestBytes     int      `json:"requestBytes"`
	Instructions     int      `json:"instructionBytes"`
	Tools            int      `json:"toolDefinitionBytes"`
	Input            int      `json:"inputBytes"`
	Additions        int      `json:"additionalToolBytes"`
	Results          int      `json:"toolResultBytes"`
	DuplicateResults int      `json:"duplicateResultBytes"`
	EstimatedInput   int64    `json:"estimatedInput"`
	Compared         bool     `json:"compared"`
	Common           int      `json:"commonItemBytes"`
	Candidate        int      `json:"candidateItemBytes"`
	Changed          []string `json:"changedFields,omitempty"`
	Limited          bool     `json:"limited,omitempty"`
}

// This independent history cannot populate the provider's usage journal.
// The replay is a single lead thread with separate main and summary requests.
type replayMeter struct {
	history cachewire.History
	rows    []replayContext
}

func (m *replayMeter) observe(ctx context.Context, turn int, req model.ModelRequest) error {
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	var body map[string]json.RawMessage
	if err = json.Unmarshal(raw, &body); err != nil {
		return err
	}
	summary := modelruntime.UsagePurposeFromContext(ctx) == modelruntime.UsagePurposeCompaction
	row := replayContext{Turn: turn, Summary: summary, RequestBytes: len(raw), Instructions: len(body["instructions"]), Tools: len(body["tools"]), Input: len(body["input"]), EstimatedInput: modelruntime.EstimateInputTokens(req)}
	seen := make(map[[sha256.Size]byte]bool)
	if req.Input != nil {
		for _, item := range req.Input.Items {
			switch v := item.(type) {
			case model.InputFunctionCallOutput:
				b, err := json.Marshal(v.Output)
				if err != nil {
					return err
				}
				row.Results += len(b)
				key := sha256.Sum256(b)
				if seen[key] {
					row.DuplicateResults += len(b)
				}
				seen[key] = true
			case model.InputAdditionalTools:
				b, err := json.Marshal(v)
				if err != nil {
					return err
				}
				row.Additions += len(b)
			}
		}
	}
	purpose := "main"
	if summary {
		purpose = "compaction"
	}
	tr := modelruntime.RequestTraceFromContext(ctx)
	scope := fingerprint([]any{tr.Binding, tr.Mode, req.FastMode})
	probe, attempt := m.history.NewTask("", "").WithAttempt(ctx, slog.New(slog.DiscardHandler), "", 1, purpose, scope)
	attempt.SetIdentity(tr.Provider, req.Model, tr.Protocol, tr.Reasoning)
	cachewire.ObserveRequestHeaders(probe, nil, body)
	prefix := cachewire.FromContext(probe)
	row.Compared, row.Common, row.Candidate = prefix.Compared, prefix.CommonBytes, prefix.CandidateBytes()
	row.Changed, row.Limited = prefix.Changed, prefix.Limited
	m.rows = append(m.rows, row)
	return nil
}
