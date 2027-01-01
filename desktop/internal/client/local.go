package client

type Workspace struct {
	ID, Path, Name, LastSessionID string
	IsOpen                        bool
	LastOpenedAt                  int64
	Sessions                      []WorkspaceSession
}
type WorkspaceSession struct {
	SessionID, Title, TaskStatus, ExecutionID string
	UpdatedAt                                 int64
	QueueCount                                int
	Archived                                  bool
}
