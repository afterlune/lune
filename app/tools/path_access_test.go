package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func TestPathGrantCoverage(t *testing.T) {
	base := filepath.Join(t.TempDir(), "approved")
	child := filepath.Join(base, "child")
	for _, tc := range []struct {
		path        string
		grant, want publictool.PathAccess
		allowed     bool
	}{
		{base, publictool.PathRead, publictool.PathRead, true},
		{child, publictool.PathReadWrite, publictool.PathRead, true},
		{child, publictool.PathRead, publictool.PathReadWrite, false},
		{child, publictool.PathReadWrite, publictool.PathReadWrite, true},
		{filepath.Dir(base), publictool.PathReadWrite, publictool.PathRead, false},
		{base + "-sibling", publictool.PathReadWrite, publictool.PathRead, false},
	} {
		grant := publictool.PathGrant{Path: base, Access: tc.grant}
		request := publictool.PathGrant{Path: tc.path, Access: tc.want}
		if PathGrantAllows([]publictool.PathGrant{grant}, request) != tc.allowed ||
			callHasPathGrant(publictool.WithApprovedPathGrant(t.Context(), grant), tc.path, tc.want) != tc.allowed {
			t.Errorf("grant %v, request %v: want allowed=%t", grant, request, tc.allowed)
		}
	}
}

func TestExternalFileToolsRequireScopedSessionGrants(t *testing.T) {
	workspace := canonicalTestDir(t)
	external := canonicalTestDir(t)
	file := filepath.Join(external, "notes.txt")
	if err := os.WriteFile(file, []byte("outside workspace"), 0o600); err != nil {
		t.Fatal(err)
	}
	readArgs := json.RawMessage(`{"path":` + quoteJSON(file) + `}`)
	reader := ReadFileTool{Workspace: workspace}
	grant, err := reader.PathAccessRequest(context.Background(), readArgs)
	if err != nil {
		t.Fatal(err)
	}
	if grant == nil || grant.Path != external || grant.Access != publictool.PathRead {
		t.Fatalf("read grant = %#v, want read access to %q", grant, external)
	}
	if result := reader.Run(context.Background(), readArgs); result.Err == nil {
		t.Fatal("external read succeeded without a grant")
	}
	readCtx := publictool.WithApprovedPathGrant(context.Background(), *grant)
	if result := reader.Run(readCtx, readArgs); result.Err != nil || !strings.Contains(result.Output, "outside workspace") {
		t.Fatalf("approved external read = %#v", result)
	}

	dirArgs, _ := json.Marshal(map[string]string{"path": external})
	dirGrant, err := reader.PathAccessRequest(t.Context(), dirArgs)
	if err != nil || dirGrant == nil || *dirGrant != *grant {
		t.Fatalf("directory grant=%v err=%v", dirGrant, err)
	}
	if result := reader.Run(t.Context(), dirArgs); result.Err == nil {
		t.Fatal("external directory exposed without grant")
	}
	if result := reader.Run(readCtx, dirArgs); result.Err != nil || !strings.Contains(result.Output, "notes.txt") {
		t.Fatalf("granted directory read=%#v", result)
	}
	writeArgs := json.RawMessage(`{"path":` + quoteJSON(filepath.Join(external, "new.txt")) + `,"content":"new"}`)
	writer := WriteFileTool{Workspace: workspace}
	writeGrant, err := writer.PathAccessRequest(context.Background(), writeArgs)
	if err != nil {
		t.Fatal(err)
	}
	if writeGrant == nil || writeGrant.Access != publictool.PathReadWrite {
		t.Fatalf("write grant = %#v, want read_write", writeGrant)
	}
	if result := writer.Run(readCtx, writeArgs); result.Err == nil {
		t.Fatal("read grant allowed external write")
	}
	writeCtx := publictool.WithApprovedPathGrant(context.Background(), *writeGrant)
	if result := writer.Run(writeCtx, writeArgs); result.Err != nil {
		t.Fatalf("approved external write failed: %v", result.Err)
	}
}

func TestRelativeTraversalAndWorkspaceSymlinkEscapeAreRejected(t *testing.T) {
	workspace := canonicalTestDir(t)
	external := canonicalTestDir(t)
	secret := filepath.Join(external, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	traversal, err := filepath.Rel(workspace, secret)
	if err != nil {
		t.Fatal(err)
	}
	reader := ReadFileTool{Workspace: workspace}
	if result := reader.Run(context.Background(), json.RawMessage(`{"path":`+quoteJSON(traversal)+`}`)); result.Err == nil || !strings.Contains(result.Err.Error(), "escapes the workspace") || !strings.Contains(result.Err.Error(), "session directory grant") {
		t.Fatalf("relative traversal result = %#v", result)
	}
	grant, err := reader.PathAccessRequest(context.Background(), json.RawMessage(`{"path":`+quoteJSON(secret)+`}`))
	if err != nil || grant == nil || grant.Path != external {
		t.Fatalf("absolute external path grant = %#v, error %v", grant, err)
	}
	link := filepath.Join(workspace, "outside-link")
	if err := os.Symlink(external, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	grant, err = (ReadFileTool{Workspace: workspace}).PathAccessRequest(context.Background(), json.RawMessage(`{"path":"outside-link"}`))
	if err == nil || grant != nil {
		t.Fatalf("workspace symlink escape grant = %#v, error %v", grant, err)
	}
}

func TestReadFileReturnsBoundedMultimodalOutput(t *testing.T) {
	workspace := canonicalTestDir(t)
	imagePath := filepath.Join(workspace, "pixel.webp")
	data := []byte("RIFF\x04\x00\x00\x00WEBP")
	if err := os.WriteFile(imagePath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := model.WithMediaSupport(t.Context(), model.MediaSupport{Images: true})
	var limit atomic.Int64
	limit.Store(int64(len(data)))
	tool := ReadFileTool{Workspace: workspace, mediaMaxBytes: &limit}
	result := tool.Run(ctx, json.RawMessage(`{"path":"pixel.webp"}`))
	if result.Err != nil {
		t.Fatalf("read_file: %v", result.Err)
	}
	if result.ModelOutput == nil || len(result.ModelOutput.Parts) != 2 {
		t.Fatalf("ModelOutput = %#v", result.ModelOutput)
	}
	image, ok := result.ModelOutput.Parts[1].(model.InputImage)
	if !ok || !strings.HasPrefix(image.ImageURL, "data:image/webp;base64,") {
		t.Fatalf("image part = %#v", result.ModelOutput.Parts[1])
	}
	limit.Store(int64(len(data) - 1))
	if result := tool.Run(ctx, json.RawMessage(`{"path":"pixel.webp"}`)); result.Err == nil || !strings.Contains(result.Err.Error(), "attachment limit") {
		t.Fatalf("oversized image result = %#v", result)
	}
}

func quoteJSON(value string) string {
	data, _ := json.Marshal(value)
	return string(data)
}

func canonicalTestDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestReadFileDetectsContentBeforePagination(t *testing.T) {
	dir := canonicalTestDir(t)
	tool := ReadFileTool{Workspace: dir}
	for _, tc := range []struct {
		name, data, args, want string
		vision                 bool
	}{
		{"no-vision", "\x89PNG\r\n\x1a\n", "", "image input", false},
		{"pagination", "\xff\xd8\xff", `,"limit":1`, "only to text", true},
		{"gif", "GIF89a", "", "unsupported binary", true},
		{"binary", "abc\x00def", "", "unsupported binary", true},
		{"png", "\x89PNG\r\n\x1a\n", `,"start_line":null,"limit":null`, "Loaded png", true},
		{"jpeg", "\xff\xd8\xff", "", "Loaded jpeg", true},
		{"id3 text", "ID3 tags are optional", "", "1 | ID3 tags", false},
		{"text", "hello\n", "", "1 | hello", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(dir, "mislabeled.jpg"), []byte(tc.data), 0600); err != nil {
				t.Fatal(err)
			}
			result := tool.Run(model.WithMediaSupport(t.Context(), model.MediaSupport{Images: tc.vision}), json.RawMessage(`{"path":"mislabeled.jpg"`+tc.args+`}`))
			text := result.Output
			if result.Err != nil {
				text = result.Err.Error()
			}
			if !strings.Contains(text, tc.want) {
				t.Fatalf("%s: %s", tc.name, text)
			}
		})
	}
}
