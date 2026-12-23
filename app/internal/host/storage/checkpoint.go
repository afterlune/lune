package storage

import (
	"errors"
	"github.com/afterlune/lune"
)

var ErrCheckpointNotFound = errors.Join(ErrNotFound, lune.ErrNotFound)
var ErrCheckpointConflict = lune.ErrCheckpointConflict

type Checkpoint = lune.Record
type CheckpointStore = lune.Store
type ResumeInput = lune.ResumeInput
