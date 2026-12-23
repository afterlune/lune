package storage

import (
	"errors"

	"github.com/afterlune/lune/core/agent"
)

var ErrCheckpointConflict = agent.ErrCheckpointConflict
var ErrCheckpointUpgradeRequired = errors.New("incompatible checkpoint: finish or discard the pending task with its original version")

type Checkpoint = agent.Record
type CheckpointStore = agent.Store
type ResumeInput = agent.ResumeInput
