package runtime

import "strings"

const CurrentSessionDataVersion = 7

func hasSessionHistory(history []byte) bool {
	trimmed := strings.TrimSpace(string(history))
	return trimmed != "" && trimmed != "null" && trimmed != "[]"
}
