package storage

import (
	"github.com/afterlune/lune"
)

var ErrCheckpointConflict = lune.ErrCheckpointConflict

type Checkpoint = lune.Record
type CheckpointStore = lune.Store
type ResumeInput = lune.ResumeInput
