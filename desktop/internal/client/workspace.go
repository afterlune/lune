package client

type Analysis struct {
	Kind, SourceSessionID, SourceExecutionID, ExecutionID, EvidenceDigest, Path string
}
type Report struct {
	SourceSessionID, SourceTitle, ExecutionID, Report string
	SourceAvailable, Stale, EvidenceVerified          bool
	TurnResult                                        struct{ Status string }
	Idle                                              bool `json:"-"`
}

type EntryInfo struct{ Name, Kind string }
type Directory struct {
	Items      []EntryInfo
	More       bool
	NextOffset int
}

type Command struct {
	ID, Status  string
	SessionID   string `json:"session_id"`
	Text        string `json:"command_text"`
	AgentID     string `json:"agent_id"`
	ExecutionID string `json:"execution_id"`
	StartedAt   string `json:"started_at"`
	FinishedAt  string `json:"finished_at"`
	Background  bool
	ExitCode    *int `json:"exit_code"`
}

func (c Command) Active() bool { return c.Status == "running" || c.Status == "stopping" }

type LogTarget struct {
	ID        string
	Cursor    *int64
	TailLines int
}

type CommandPage struct {
	Command       Command
	Output, Error string
	Cursor        int64
	Next          int64 `json:"next_cursor"`
	End           int64 `json:"end_cursor"`
	Gap           *struct{ From, To int64 }
	Truncated     bool
}

type Location struct{ Path, Name string }
