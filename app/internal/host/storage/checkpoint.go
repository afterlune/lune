package storage

import (
	"errors"

	agent "github.com/afterlune/lune"
)

var ErrCheckpointConflict = agent.ErrCheckpointConflict
var ErrCheckpointUpgradeRequired = errors.New("incompatible checkpoint: finish or discard the pending task with its original version")

type Checkpoint = agent.Record
type CheckpointStore = agent.Store
type ResumeInput = agent.ResumeInput
