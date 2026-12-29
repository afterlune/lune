package tools

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
)

func TestBuiltInToolSets(t *testing.T) {
	for _, tc := range []struct {
		set   BuiltInToolSet
		names []string
	}{
		{BuiltInToolsAll, []string{"read_file", "write_file", "edit_file", "command", "web_search", "web_fetch"}},
		{BuiltInToolsWeb, []string{"web_search", "web_fetch"}},
		{BuiltInToolsNone, nil},
	} {
		opts := ToolsetOptions{BuiltIns: tc.set}
		if tc.set == BuiltInToolsAll {
			opts.Workspace = t.TempDir()
		}
		set, err := NewToolset(opts)
		if err != nil {
			t.Fatal(err)
		}
		defer set.Close(t.Context())
		var names []string
		for _, reg := range set.Registrations() {
			names = append(names, reg.Tool.Definition().Name)
		}
		if !slices.Equal(names, tc.names) {
			t.Fatalf("tool set %q registered %v, want %v", tc.set, names, tc.names)
		}
	}
}

func TestBuiltInDescriptionsRetainKeyConstraints(t *testing.T) {
	definitions := map[string]model.FunctionTool{
		"read_file":  ReadFileTool{}.Definition(),
		"write_file": WriteFileTool{}.Definition(),
		"edit_file":  EditFileTool{}.Definition(),
		"command":    CommandTool{}.Definition(),
		"status":     CommandControlTool{}.Definition(),
		"stop":       CommandControlTool{Stop: true}.Definition(),
		"web_search": WebSearchTool{}.Definition(),
		"web_fetch":  WebFetchTool{}.Definition(),
	}
	want := map[string][]string{
		"read_file":  {"sorted direct children", "line range", "line numbers", "next start_line", "more content", "workspace or absolute", "start_line and limit to null", "png", "jpeg", "webp", "audio", "mp3", "wav", "video", "mp4", "webm", "mov"},
		"write_file": {"create or replace", "complete contents", "complete untruncated read_file", "external changes"},
		"edit_file":  {"unique exact text match", "non-overlapping", "original file", "crlf"},
		"command":    {"partial effects", "workspace command", "64 KB", "background=true", "session", "command_status", "command_stop"},
		"status":     {"this agent's command", "byte cursor", "wait up to 5 seconds", "start receipt"},
		"stop":       {"command owned by this agent", "does not mean it succeeded"},
		"web_search": {"titles", "URLs", "snippets", "do not use for local"},
		"web_fetch":  {"HTTP(S)", "title", "readable text"},
	}
	for name, terms := range want {
		description := strings.ToLower(definitions[name].Description)
		for _, term := range terms {
			if !strings.Contains(description, strings.ToLower(term)) {
				t.Errorf("%s description %q is missing %q", name, description, term)
			}
		}
	}
}

func TestCommandSchemasKeepExecutionConstraints(t *testing.T) {
	for _, schema := range []string{commandSchema, terminalSchema} {
		if !json.Valid([]byte(schema)) {
			t.Fatalf("invalid command schema: %s", schema)
		}
		for _, text := range []string{"Required with sandbox_permissions=network", "Do not detach", "default 1000", "No default for background commands"} {
			if !strings.Contains(schema, text) {
				t.Errorf("command schema missing %q", text)
			}
		}
	}
	for _, text := range []string{"Foreground only", "read-only workspace", "temporary HOME", "no network", "command_input", "screen revision", "80x24", "9000 cells"} {
		if !strings.Contains(terminalSchema, text) || strings.Contains(commandSchema, text) {
			t.Errorf("expected %q only for interactive commands", text)
		}
	}
}

func TestToolContractsExcludeExecutionPreferences(t *testing.T) {
	for _, def := range []model.FunctionTool{CommandTool{}.Definition(), ReadFileTool{}.Definition(), EditFileTool{}.Definition()} {
		text := strings.ToLower(def.Description + " " + string(def.Parameters))
		for _, phrase := range []string{"rg --files", "workspace/auto", "read-only mode", "read-only permissions", "use command for", "streamed in chunks"} {
			if strings.Contains(text, phrase) {
				t.Errorf("%s includes %q", def.Name, phrase)
			}
		}
	}
}
