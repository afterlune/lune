package modelruntime

import (
	"strings"
	"testing"
)

func TestParseCategorySelectionRevealsRequestedTools(t *testing.T) {
	categories := []ToolCategory{{Name: "files", Description: "Files"}, {Name: "web", Description: "Web"}}
	category, tools, err := ParseCategorySelection(`{"category":"files","tools":[" read_file ","read_file",""]}`, categories)
	if err != nil {
		t.Fatal(err)
	}
	if category != "files" {
		t.Fatalf("category = %q", category)
	}
	if len(tools) != 1 || tools[0] != "read_file" {
		t.Fatalf("tools = %v, want deduplicated read_file", tools)
	}
}

func TestParseCategorySelectionWithoutToolsKeepsWholeCategory(t *testing.T) {
	categories := []ToolCategory{{Name: "files", Description: "Files"}}
	category, tools, err := ParseCategorySelection(`{"category":"files"}`, categories)
	if err != nil {
		t.Fatal(err)
	}
	if category != "files" || len(tools) != 0 {
		t.Fatalf("category=%q tools=%v, want the whole category", category, tools)
	}
}

func TestParseCategorySelectionRejectsUnknownFields(t *testing.T) {
	categories := []ToolCategory{{Name: "files", Description: "Files"}}
	if _, _, err := ParseCategorySelection(`{"category":"files","tool":["read_file"]}`, categories); err == nil {
		t.Fatal("unknown field was accepted")
	}
	if _, _, err := ParseCategorySelection(`{"category":"missing"}`, categories); err == nil {
		t.Fatal("unknown category was accepted")
	}
}

func TestCategorySelectorOffersOptionalToolNames(t *testing.T) {
	definition, err := CategorySelectorDefinition([]ToolCategory{{Name: "files", Description: "Files"}})
	if err != nil {
		t.Fatal(err)
	}
	parameters := string(definition.Parameters)
	if !strings.Contains(parameters, "empty array") || !strings.Contains(parameters, "Exact names or declared aliases") || !strings.Contains(definition.Description, "files: Files") {
		t.Fatalf("category selector descriptions: %s %s", definition.Description, parameters)
	}
	if !strings.Contains(parameters, `"tools"`) {
		t.Fatalf("selector does not expose tool names: %s", parameters)
	}
	if !strings.Contains(parameters, `"required":["category","tools"]`) {
		t.Fatalf("strict schema must require both fields: %s", parameters)
	}
	if definition.Strict == nil || !*definition.Strict {
		t.Fatal("selector lost strict mode")
	}
}
