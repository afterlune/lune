package storage

import (
	"errors"

	"github.com/afterlune/lune"
)

var ErrCheckpointConflict = lune.ErrCheckpointConflict
var ErrCheckpointUpgradeRequired = errors.New("incompatible checkpoint: finish or discard the pending task with its original version")

type Checkpoint = lune.Record
type CheckpointStore = lune.Store
type ResumeInput = lune.ResumeInput
