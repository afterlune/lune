package modeladapters

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// Options binds one model using the same protocol names as the application.
// MaxOutputTokens is required for Anthropic Messages. Enable media only when
// both the endpoint and the selected model support it.
type Options struct {
	// Protocol is responses, chat-completions, anthropic-messages or gemini-native.
	Protocol            string
	Model               string
	BaseURL             string
	APIKey              string `json:"-"`
	MaxOutputTokens     int64
	SupportsInputImages bool
	SupportsInputAudio  bool
	SupportsInputVideo  bool
	// Stream forwards text deltas to the session while waiting for a complete reply.
	Stream bool
}

// New constructs a portable model with explicit credentials. It never reads
// application settings, account state or environment credentials.
func New(opts Options) (lune.Model, error) {
	if strings.TrimSpace(opts.APIKey) == "" {
		return nil, errors.New("an explicit API key is required")
	}
	profile := model.ModelProfile{
		Provider: opts.Protocol, Model: opts.Model, MaxOutputTokens: opts.MaxOutputTokens,
		SupportsInputImages: opts.SupportsInputImages,
		SupportsInputAudio:  opts.SupportsInputAudio,
		SupportsInputVideo:  opts.SupportsInputVideo,
	}
	cfg := modelruntime.Config{
		DefaultModel: "default", Models: map[string]model.ModelProfile{"default": profile},
		Providers: map[string]modelruntime.ProviderConfig{
			opts.Protocol: {Protocol: opts.Protocol, BaseURL: opts.BaseURL, APIKey: opts.APIKey},
		},
	}
	catalog, err := modelruntime.NewProviderCatalogWithHostProviders(cfg, nil, Adapters())
	if err != nil {
		return nil, err
	}
	client, err := catalog.NewClient(cfg.DefaultModel)
	if err != nil {
		return nil, err
	}
	provider, _ := catalog.ProviderConfig(profile.Provider)
	return &portableModel{client: client, stream: opts.Stream, profile: profile, binding: modelruntime.ContextKey(profile.Provider, profile.Model, provider)}, nil
}

type portableModel struct {
	client  *modelruntime.Client
	stream  bool
	profile model.ModelProfile
	binding string
}

func (p *portableModel) ModelBinding() string { return p.binding }

type continuation struct {
	Binding string
	Input   model.ResponseInput
}

func (p *portableModel) Next(ctx context.Context, req lune.Request) (lune.Turn, error) {
	var turn lune.Turn
	items, err := p.history(req.Context)
	if err != nil {
		return turn, err
	}
	request := model.ModelRequest{Model: p.profile.Model, Instructions: req.Instructions, Input: model.NewResponseInputItems(items...), Stream: p.stream}
	if p.profile.MaxOutputTokens > 0 {
		limit := p.profile.MaxOutputTokens
		request.MaxOutputTokens = &limit
	}
	for _, d := range req.Tools {
		schema := json.RawMessage(d.Schema)
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		request.Tools = append(request.Tools, model.FunctionTool{Name: d.Name, Description: d.Description, Parameters: schema})
	}
	var response *model.ModelResponse
	if p.stream {
		response, err = p.client.StreamResponse(ctx, request, func(event model.ModelStreamEvent) error {
			if event.Type == model.ModelStreamTextDelta && req.Delta != nil {
				req.Delta(event.Delta)
			}
			return ctx.Err()
		})
	} else {
		response, err = p.client.CreateResponse(ctx, request)
	}
	if err != nil {
		return turn, err
	}
	if response == nil || response.Status != "" && response.Status != "completed" {
		return turn, errors.New("model did not complete its response")
	}
	if response.ProviderContext != nil && response.ProviderContext.Protocol != p.profile.Provider {
		return turn, errors.New("mismatched protocol continuation")
	}
	turn.Text = modelruntime.ResponseText(response.Output)
	for _, v := range modelruntime.FunctionCalls(response.Output) {
		turn.Calls = append(turn.Calls, lune.Call{ID: v.CallID, Name: v.Name, Input: v.Arguments})
	}
	native := response.ProviderContext != nil
	for _, item := range response.Output {
		switch item.(type) {
		case model.OutputFunctionCall, model.OutputMessage:
		case model.OutputReasoning:
			native = true
		default:
			return lune.Turn{}, fmt.Errorf("unsupported model output %T", item)
		}
	}
	if native {
		history, err := modelruntime.AppendResponseHistory(nil, response)
		if err != nil {
			return lune.Turn{}, err
		}
		turn.Continuation, err = json.Marshal(continuation{p.binding, *model.NewResponseInputItems(history...)})
		if err != nil {
			return lune.Turn{}, err
		}
	}
	u := response.Usage
	turn.Usage = lune.Usage{Input: int(u.InputTokens), Output: int(u.OutputTokens), Cached: int(u.InputTokensDetails.CachedTokens)}
	return turn, nil
}

func (p *portableModel) history(entries []lune.Entry) ([]model.InputItem, error) {
	var items []model.InputItem
	for i := 0; i < len(entries); {
		e := entries[i]
		if len(e.User) > 0 {
			parts, err := p.parts(e.User)
			if err != nil {
				return nil, err
			}
			items = append(items, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageContentParts(parts...)})
			i++
			continue
		}
		n := 0
		if e.Reply != nil {
			n = e.Reply.CallCount
		}
		if n < 0 || n > len(entries)-i || (n == 0) != (e.Call.ID == "") {
			return nil, errors.New("invalid tool batch in model history")
		}
		if e.Reply != nil && len(e.Reply.Continuation) > 0 {
			var data continuation
			if err := json.Unmarshal(e.Reply.Continuation, &data); err != nil || data.Binding != p.binding || len(data.Input.Items) == 0 {
				return nil, errors.New("invalid or foreign model continuation")
			}
			items = append(items, data.Input.Items...)
		} else {
			text := e.Final
			if n > 0 {
				text = e.Reply.Text
			}
			if text != "" {
				items = append(items, model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(text)})
			}
			for _, entry := range entries[i : i+n] {
				c := entry.Call
				items = append(items, model.InputFunctionCall{CallID: c.ID, Name: c.Name, Arguments: c.Input})
			}
		}
		// Keep every call before the first output, including after a partial batch
		// was committed and recovered by another process.
		for _, entry := range entries[i : i+n] {
			if entry.Call.ID == "" {
				return nil, errors.New("missing tool identity in model history")
			}
			parts, err := p.parts(entry.Output)
			if err != nil {
				return nil, err
			}
			out := model.NewToolOutputParts(parts...)
			if entry.Output.MediaBytes() == 0 {
				out = model.NewToolOutputText(entry.Output.Display())
			}
			items = append(items, model.InputFunctionCallOutput{CallID: entry.Call.ID, Output: out})
		}
		i += max(n, 1)
	}
	return items, nil
}

func (p *portableModel) parts(content lune.Content) ([]model.ContentPart, error) {
	var parts []model.ContentPart
	for _, part := range content {
		m := part.Media
		if m == nil {
			parts = append(parts, model.InputText{Text: part.Text})
			continue
		}
		data := base64.StdEncoding.EncodeToString(m.Data)
		kind, format, _ := strings.Cut(m.MIME, "/")
		switch m.MIME {
		case "audio/mpeg":
			format = "mp3"
		case "video/quicktime":
			format = "mov"
		}
		switch {
		case kind == "image" && p.profile.SupportsInputImages:
			parts = append(parts, model.InputImage{ImageURL: "data:" + m.MIME + ";base64," + data, Detail: "auto"})
		case kind == "audio" && p.profile.SupportsInputAudio && model.AudioMIME(format) == m.MIME:
			parts = append(parts, model.InputAudio{Format: format, Data: data})
		case kind == "video" && p.profile.SupportsInputVideo && model.VideoMIME(format) == m.MIME:
			parts = append(parts, model.InputVideo{Format: format, Data: data})
		default:
			return nil, fmt.Errorf("%w: %s", lune.ErrUnsupportedMedia, m.MIME)
		}
	}
	return parts, nil
}
