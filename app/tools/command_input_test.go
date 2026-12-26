package tools

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTerminalControlKeys(t *testing.T) {
	for key := 'a'; key <= 'z'; key++ {
		name := "ctrl-" + string(key)
		for _, v := range []string{name, strings.ToUpper(name)} {
			if got := terminalKey(v); got != string(key-'a'+1) {
				t.Errorf("%s = %q", v, got)
			}
		}
	}
	for _, wrong := range []string{"ctrl-", "ctrl-aa", "ctrl-7", "ctrl-!a", "other"} {
		if terminalKey(wrong) != "" {
			t.Fatal("accepted", wrong)
		}
	}
	var c CommandTool
	if !c.OwnsCall(t.Context(), json.RawMessage(`{"command":"true","tty":true}`)) || c.OwnsCall(t.Context(), json.RawMessage(`{"command":"true"}`)) {
		t.Fatal("command override owns terminal launch")
	}
}
