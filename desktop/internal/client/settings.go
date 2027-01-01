package client

type SessionSettings struct {
	ModelProfile, ReasoningEffort, PermissionMode, Recovery string
	ContextWindow, MaxOutputTokens, ReserveOutputTokens     *int64
	AutoCompact                                             *bool
	AutoCompactThreshold                                    *float64
}
type Role struct {
	Profile, Effort string
	Context         int64 `json:"context_window"`
	Output          int64 `json:"max_output_tokens"`
}
type Roles struct{ Planning, Execution, Subagent Role }

type Model struct {
	Profile, Provider, Model, DisplayName                       string
	ContextWindow, MaxOutputTokens                              int64
	SupportsInputImages, SupportsInputAudio, SupportsInputVideo bool
}

type Permission struct {
	Mode, MaxMode string
	Modes         []string
}

type Usage struct {
	Requests, Measured, Input, Output, Reasoning, Total, Cached, Unconfirmed int64
	EstimatedInput                                                           int64 `json:"estimated_input"`
	CacheInput                                                               int64 `json:"cache_input"`
	CacheCreated                                                             int64 `json:"cache_creation"`
	CacheWrite                                                               int64 `json:"cache_write"`
	Speed                                                                    *struct{ GenerationTPS, ThroughputTPS, AverageTTFTMs float64 }
}

type UsageRecord struct {
	RequestID         string `json:"request_id"`
	Attempt           int    `json:"request_attempt"`
	Available, Unsent bool
	Timing            struct {
		StartedAtMs, RequestDurationMs, GenerationDurationMs int64
		TTFTMs                                               *int64
		GenerationTokens                                     float64
		Estimated                                            bool
	}

	Provider, Model, Purpose string
	Failed                   bool
	Profile                  string `json:"model_profile"`
	Effort                   string `json:"reasoning_effort"`
	Context                  int64  `json:"context_window"`
	MaxOutput                int64  `json:"max_output_tokens"`
	ExecutionID              string `json:"execution_id"`
	AgentID                  string `json:"agent_id"`
	Usage                    struct {
		Input        int64 `json:"input_tokens"`
		Output       int64 `json:"output_tokens"`
		InputDetails struct {
			Cached int64 `json:"cached_tokens"`
		} `json:"input_tokens_details"`
	}
}

func (s Session) LastRequest() *UsageRecord {
	for i := len(s.UsageRequests) - 1; i >= 0; i-- {
		r := &s.UsageRequests[i]
		if (r.AgentID == "" || r.AgentID == "lead") && (r.Purpose == "" || r.Purpose == "main") {
			return r
		}
	}
	return nil
}
