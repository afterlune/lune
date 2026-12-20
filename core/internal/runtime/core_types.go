package runtime

import (
	projectconfig "github.com/afterlune/lune/core/internal/config"
	"github.com/afterlune/lune/core/storage"
)

const (
	DefaultAutoCompactThreshold = projectconfig.DefaultAutoCompactThreshold
	DefaultAttachmentMaxFiles   = projectconfig.DefaultAttachmentMaxFiles
)

// ErrSessionInUse indicates that another Core instance already owns a session.
var ErrSessionInUse = storage.ErrSessionInUse

const (
	DefaultAttachmentMaxFileBytes  = projectconfig.DefaultAttachmentMaxFileBytes
	DefaultAttachmentMaxTotalBytes = projectconfig.DefaultAttachmentMaxTotalBytes
)

const (
	PermissionReadOnly  PermissionMode = "read-only"
	PermissionWorkspace PermissionMode = "workspace"

	PermissionFullAccess PermissionMode = "full-access"
)
