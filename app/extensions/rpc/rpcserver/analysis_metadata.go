package rpcserver

import (
	core "github.com/afterlune/lune/app/internal/host"
)

// resolveAnalysisMetadata returns the durable analysis link and rejects
// request fields that disagree with it.
func resolveAnalysisMetadata(saved core.Session, kind string, requested core.AnalysisMetadata) (core.AnalysisMetadata, bool, *rpcError) {
	if saved.Analysis == nil {
		return core.AnalysisMetadata{}, false, &rpcError{Code: -32602, Message: "session has no saved analysis link"}
	}
	metadata := *saved.Analysis
	if metadata.Kind != kind {
		return core.AnalysisMetadata{}, false, &rpcError{Code: -32602, Message: "session analysis kind does not match request"}
	}
	fields := []struct {
		name      string
		requested string
		stored    string
	}{
		{"sourceSessionId", requested.SourceSessionID, metadata.SourceSessionID},
		{"sourceExecutionId", requested.SourceExecutionID, metadata.SourceExecutionID},
		{"executionId", requested.ExecutionID, metadata.ExecutionID},
		{"evidence digest", requested.EvidenceDigest, metadata.EvidenceDigest},
		{"path", requested.Path, metadata.Path},
	}
	for _, field := range fields {
		if field.requested != "" && field.requested != field.stored {
			return core.AnalysisMetadata{}, false, &rpcError{Code: -32602, Message: field.name + " does not match saved analysis metadata"}
		}
	}
	if metadata.Kind != "review" && metadata.SourceSessionID == "" || metadata.ExecutionID == "" || len(metadata.EvidenceDigest) != 64 {
		return core.AnalysisMetadata{}, false, &rpcError{Code: -32603, Message: "saved analysis metadata is incomplete"}
	}
	return metadata, true, nil
}

func verifiedDigest(verified bool, digest string) string {
	if !verified {
		return ""
	}
	return digest
}
