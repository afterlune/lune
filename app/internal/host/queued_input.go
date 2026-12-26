package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

type QueuedInput struct {
	Input           string   `json:"input"`
	AttachmentNames []string `json:"attachmentNames,omitempty"`
	Version         string   `json:"version"`
}

func queuedInputVersion(q storage.QueuedTurn) string {
	digest := sha256.New()
	fmt.Fprintf(digest, "%s:%d:", q.QueueID, q.UpdatedAt.UnixNano())
	digest.Write(q.Request)
	return fmt.Sprintf("%x", digest.Sum(nil))
}

// QueuedInput returns only the editable text and attachment names for an
// unstarted turn. The returned version is required by ReplaceQueuedTurnInput.
func (r *SessionRuntime) QueuedInput(ctx context.Context, executionID string) (QueuedInput, error) {
	if r == nil || r.core == nil || ctx == nil || executionID == "" {
		return QueuedInput{}, errors.New("session runtime, context and execution id are required")
	}
	q, found, err := r.core.queue.store.QueuedTurnByExecutionID(ctx, r.sessionID, executionID)
	if err != nil {
		return QueuedInput{}, err
	}
	if !found {
		return QueuedInput{}, ErrTurnNotFound
	}
	stored, err := editableTurn(q)
	if err != nil {
		return QueuedInput{}, err
	}
	text, _, err := stored.promptParts()
	if err != nil {
		return QueuedInput{}, err
	}
	out := QueuedInput{Input: text, Version: queuedInputVersion(q)}
	if stored.Attachments != nil {
		out.AttachmentNames = stored.Attachments.Names
	}
	return out, nil
}

func (r storedTurnRequest) promptParts() (string, []model.ContentPart, error) {
	var input model.ResponseInput
	if err := json.Unmarshal(r.Input, &input); err != nil {
		return "", nil, err
	}
	if r.Attachments == nil && input.Text != nil {
		return *input.Text, nil, nil
	}
	invalid := errors.New("this structured turn has no editable prompt")
	if r.Attachments == nil || len(r.Attachments.Names) == 0 || r.Attachments.Parts < len(r.Attachments.Names) || len(input.Items) != 1 {
		return "", nil, invalid
	}
	message, ok := input.Items[0].(model.InputMessage)
	if !ok || message.Role != model.RoleUser {
		return "", nil, invalid
	}
	parts := message.Content.Parts
	switch len(parts) - r.Attachments.Parts {
	case 0:
		return "", parts, nil
	case 1:
		if prompt, ok := parts[0].(model.InputText); ok {
			return prompt.Text, parts[1:], nil
		}
	}
	return "", nil, invalid
}

func (r storedTurnRequest) editedInput(edit QueuedEdit) (TaskInput, error) {
	if edit.Input.attachments != nil {
		if edit.ClearAttachments {
			return TaskInput{}, errors.New("cannot both replace and clear attachments")
		}
		return edit.Input, nil
	}
	_, parts, err := r.promptParts()
	if err != nil {
		return TaskInput{}, err
	}
	var prompt *string
	if err = json.Unmarshal(edit.Input.Raw, &prompt); err != nil || prompt == nil {
		return TaskInput{}, errors.New("queued edit requires a plain text prompt")
	}
	if len(parts) != 0 && !edit.ClearAttachments {
		return NewAttachedTaskInput(*prompt, r.Attachments.Names, parts)
	}
	if *prompt == "" {
		return TaskInput{}, errors.New("empty queued input")
	}
	return edit.Input, nil
}
