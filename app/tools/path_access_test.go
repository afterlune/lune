package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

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
	grant, err = (ListDirTool{Workspace: workspace}).PathAccessRequest(context.Background(), json.RawMessage(`{"path":"outside-link"}`))
	if err == nil || grant != nil {
		t.Fatalf("workspace symlink escape grant = %#v, error %v", grant, err)
	}
}

func TestReadImageToolReturnsBoundedMultimodalOutput(t *testing.T) {
	workspace := canonicalTestDir(t)
	imagePath := filepath.Join(workspace, "pixel.webp")
	data := []byte("RIFF\x04\x00\x00\x00WEBP")
	if err := os.WriteFile(imagePath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	tool := ReadImageTool{Workspace: workspace, MaxFileBytes: int64(len(data))}
	result := tool.Run(context.Background(), json.RawMessage(`{"path":"pixel.webp"}`))
	if result.Err != nil {
		t.Fatalf("read_image: %v", result.Err)
	}
	if result.ModelOutput == nil || len(result.ModelOutput.Parts) != 2 {
		t.Fatalf("ModelOutput = %#v", result.ModelOutput)
	}
	image, ok := result.ModelOutput.Parts[1].(model.InputImage)
	if !ok || !strings.HasPrefix(image.ImageURL, "data:image/webp;base64,") {
		t.Fatalf("image part = %#v", result.ModelOutput.Parts[1])
	}
	tool.MaxFileBytes = int64(len(data) - 1)
	if result := tool.Run(context.Background(), json.RawMessage(`{"path":"pixel.webp"}`)); result.Err == nil || !strings.Contains(result.Err.Error(), "attachment limit") {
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
