package agentloop

import (
	"encoding/json"
	"errors"
	"slices"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// ToolReceipt is the private record shared by invocation storage and the
// out-of-order entries of a batch. Only Result().Output goes to the model.
type ToolReceipt struct {
	DeviceReceipt  json.RawMessage          `json:"device_receipt,omitempty"`
	Outcome        model.ToolOutcome        `json:"outcome,omitzero"`
	Private        lune.PrivateReceipt      `json:"private,omitzero"`
	ID             string                   `json:"id,omitempty"`
	Status         string                   `json:"status,omitempty"`
	CallID         string                   `json:"call_id"`
	Output         model.ToolOutput         `json:"output"`
	TranscriptOnly model.ToolOutput         `json:"transcript_only"`
	Suspend        *publictool.SuspendError `json:"suspend,omitempty"`
}

func ReceiptFromOutput(out model.InputFunctionCallOutput) ToolReceipt {
	r := ToolReceipt{Outcome: out.Outcome, ID: out.ID, Status: out.Status, Private: out.Private, CallID: out.CallID, Output: out.Output}
	if out.TranscriptOnly != nil {
		r.TranscriptOnly = model.NewToolOutputParts(out.TranscriptOnly...)
	}
	return r
}

func (r ToolReceipt) Result() model.InputFunctionCallOutput {
	return model.InputFunctionCallOutput{Outcome: r.Outcome, ID: r.ID, Status: r.Status, Private: r.Private, CallID: r.CallID, Output: r.Output, TranscriptOnly: r.TranscriptOnly.Parts}
}

func (r ToolReceipt) clone() (ToolReceipt, error) {
	r.DeviceReceipt = slices.Clone(r.DeviceReceipt)
	var err error
	if r.Output, err = modelruntime.CloneToolOutput(r.Output); err != nil {
		return ToolReceipt{}, err
	}
	if r.TranscriptOnly, err = modelruntime.CloneToolOutput(r.TranscriptOnly); err != nil {
		return ToolReceipt{}, err
	}
	if r.Suspend != nil {
		w := *r.Suspend
		if len(w.Metadata) > 0 && !json.Valid(w.Metadata) {
			return ToolReceipt{}, errors.New("invalid suspended tool metadata")
		}
		w.Metadata = slices.Clone(w.Metadata)
		if w.ResumeAt != nil {
			ts := w.ResumeAt.UTC()
			w.ResumeAt = &ts
		}
		r.Suspend = &w
	}
	return r, nil
}
