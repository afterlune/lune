package modelruntime

import (
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
)

func TestValidateInputAttachments(t *testing.T) {
	dataURL := func(value string) string {
		return "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte(value))
	}
	taskInputWithImages := func(images ...model.InputImage) *model.ResponseInput {
		parts := make([]model.ContentPart, len(images))
		for i, img := range images {
			parts[i] = img
		}
		return model.NewResponseInputItems(model.InputMessage{
			Role:    model.RoleUser,
			Content: model.NewMessageContentParts(parts...),
		})
	}

	tests := []struct {
		name    string
		images  []model.InputImage
		limits  AttachmentLimits
		wantErr string
	}{
		{
			name:   "within per-file and total limits",
			images: []model.InputImage{{ImageURL: dataURL("1234")}, {ImageURL: dataURL("567")}},
			limits: AttachmentLimits{MaxFiles: 2, MaxFileBytes: 4, MaxTotalBytes: 7, Explicit: true},
		},
		{
			name:   "case-insensitive data URL header",
			images: []model.InputImage{{ImageURL: "DATA:IMAGE/PNG;BASE64,MTIz"}},
			limits: AttachmentLimits{MaxFiles: 5, MaxFileBytes: 3, MaxTotalBytes: 20 << 20, Explicit: true},
		},
		{
			name:   "URL-escaped base64 payload",
			images: []model.InputImage{{ImageURL: "data:image/png;base64,%2B%2F8%3D"}},
			limits: AttachmentLimits{MaxFiles: 5, MaxFileBytes: 2, MaxTotalBytes: 20 << 20, Explicit: true},
		},
		{
			name:    "malformed URL escape",
			images:  []model.InputImage{{ImageURL: "data:image/png;base64,%2G%2F8%3D"}},
			wantErr: "valid base64",
		},
		{
			name:    "too many images",
			images:  []model.InputImage{{ImageURL: dataURL("1")}, {ImageURL: dataURL("2")}},
			limits:  AttachmentLimits{MaxFiles: 1, MaxFileBytes: 10 << 20, MaxTotalBytes: 20 << 20, Explicit: true},
			wantErr: "attachments.maxFiles",
		},
		{
			name:    "file byte limit",
			images:  []model.InputImage{{ImageURL: dataURL("12345")}},
			limits:  AttachmentLimits{MaxFiles: 5, MaxFileBytes: 4, MaxTotalBytes: 20 << 20, Explicit: true},
			wantErr: "attachments.maxFileBytes",
		},
		{
			name:    "total byte limit",
			images:  []model.InputImage{{ImageURL: dataURL("1234")}, {ImageURL: dataURL("5678")}},
			limits:  AttachmentLimits{MaxFiles: 5, MaxFileBytes: 10 << 20, MaxTotalBytes: 7, Explicit: true},
			wantErr: "attachments.maxTotalBytes",
		},
		{
			name:    "remote image cannot satisfy byte limits",
			images:  []model.InputImage{{ImageURL: "https://example.test/image.png"}},
			limits:  AttachmentLimits{MaxFiles: 5, MaxFileBytes: 10 << 20, MaxTotalBytes: 1024, Explicit: true},
			wantErr: "size cannot be verified",
		},
		{
			name:   "remote image with count-only limit",
			images: []model.InputImage{{FileID: "file-1"}},
			limits: AttachmentLimits{MaxFiles: 1, MaxFileBytes: 10 << 20, MaxTotalBytes: 20 << 20, Explicit: false},
		},
		{
			name:   "remote image allowed when not explicit",
			images: []model.InputImage{{ImageURL: "https://example.test/image.png"}},
			limits: AttachmentLimits{MaxFiles: 5, MaxFileBytes: 10 << 20, MaxTotalBytes: 20 << 20, Explicit: false},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := taskInputWithImages(test.images...)
			err := ValidateInputAttachments(input, test.limits)
			if test.wantErr == "" && err != nil {
				t.Fatalf("ValidateInputAttachments error: %v", err)
			}
			if test.wantErr != "" && (err == nil || !strings.Contains(err.Error(), test.wantErr)) {
				t.Fatalf("ValidateInputAttachments error = %v, want substring %q", err, test.wantErr)
			}
		})
	}
}

func TestMixedMediaLimitsAndReplay(t *testing.T) {
	input := model.NewResponseInputItems(model.InputFunctionCallOutput{CallID: "one", Output: model.NewToolOutputParts(model.InputAudio{Data: "YQ==", Format: "mp3"}, model.InputVideo{Data: "Yg==", Format: "mp4"}, model.InputImage{ImageURL: "data:image/png;base64,Yw=="})})
	limits := AttachmentLimits{MaxFiles: 3, MaxTotalBytes: 3, MaxFileBytes: 1}
	if err := ValidateInputAttachments(input, limits); err != nil {
		t.Fatal(err)
	}
	limits.MaxTotalBytes--
	if err := ValidateInputAttachments(input, limits); err == nil {
		t.Fatal("combined limit ignored")
	}
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	var replay model.ResponseInput
	if err := json.Unmarshal(raw, &replay); err != nil {
		t.Fatal(err)
	}
	clone, err := CloneResponseInput(replay)
	if err != nil || !reflect.DeepEqual(*input, clone) {
		t.Fatalf("clone: %#v %v", clone, err)
	}
	req := model.ModelRequest{Input: &clone}
	c := Client{profile: model.ModelProfile{Model: "test", SupportsInputImages: true, SupportsInputAudio: true, SupportsInputVideo: true}, extendedAudio: true}
	if err := c.prepareMedia(&req); err != nil {
		t.Fatal(err)
	}
	if EstimateInputTokens(req) < 512 {
		t.Fatal("media omitted from estimate")
	}
	c.profile.SupportsInputVideo = false
	if err := c.prepareMedia(&req); err == nil {
		t.Fatal("video replayed without capability")
	}
	c.profile.SupportsInputVideo = true
	req.Model = "override"
	if err := c.prepareMedia(&req); err == nil {
		t.Fatal("override inherited capabilities")
	}
}
