package gemini

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
	wire "github.com/afterlune/lune/app/internal/host/model/transport"
)

type requestBody struct {
	Contents          []content        `json:"contents"`
	SystemInstruction *content         `json:"systemInstruction,omitempty"`
	Tools             []map[string]any `json:"tools,omitempty"`
	ToolConfig        map[string]any   `json:"toolConfig,omitempty"`
	GenerationConfig  map[string]any   `json:"generationConfig,omitempty"`
}

func encodeRequest(request model.ModelRequest, profile model.ModelProfile, id, scope string) (requestBody, error) {
	history := historyEncoder{calls: make(map[string]toolCall)}
	if request.Instructions != "" {
		history.system = append(history.system, part("text", request.Instructions))
	}
	if request.Input != nil {
		if request.Input.Text != nil {
			history.add("user", "message", part("text", *request.Input.Text))
		}
		for index := 0; index < len(request.Input.Items); index++ {
			item := request.Input.Items[index]
			if opaque, ok := item.(model.ProviderContext); ok {
				if opaque.Protocol != Protocol {
					continue
				}
				count, err := history.native(opaque, scope, request.Input.Items[index+1:])
				if err != nil {
					return requestBody{}, err
				}
				index += count
			} else if err := history.input(item); err != nil {
				return requestBody{}, err
			}
		}
	}
	body := requestBody{Contents: history.contents}
	if len(history.system) != 0 {
		body.SystemInstruction = &content{Parts: history.system}
	}
	if len(body.Contents) == 0 {
		return body, errors.New("Gemini requires conversation content")
	}
	declarations := make([]map[string]any, 0, len(request.Tools))
	for _, tool := range request.Tools {
		function, ok := tool.(model.FunctionTool)
		if !ok {
			return body, fmt.Errorf("Gemini does not support tool definition %T", tool)
		}
		declaration := map[string]any{"name": function.Name}
		if function.Description != "" {
			declaration["description"] = function.Description
		}
		if len(function.Parameters) != 0 {
			declaration["parametersJsonSchema"] = json.RawMessage(function.Parameters)
		}
		declarations = append(declarations, declaration)
	}
	if len(declarations) != 0 {
		body.Tools = []map[string]any{{"functionDeclarations": declarations}}
	}
	if request.ToolChoice != nil {
		cfg, err := toolChoice(*request.ToolChoice)
		if err != nil {
			return body, err
		}
		if cfg != nil {
			body.ToolConfig = map[string]any{"functionCallingConfig": cfg}
		}
	}
	body.GenerationConfig = generationConfig(request, profile, id)
	if request.Text != nil {
		format := request.Text.Format
		switch format.Type {
		case model.TextFormatText:
		case model.TextFormatJSONObject, model.TextFormatJSONSchema:
			body.GenerationConfig["responseMimeType"] = "application/json"
			if len(format.Schema) != 0 {
				body.GenerationConfig["responseJsonSchema"] = format.Schema
			} else if format.Type == model.TextFormatJSONSchema {
				return body, errors.New("Gemini structured output requires a JSON schema")
			}
		default:
			return body, fmt.Errorf("unsupported Gemini response format %q", format.Type)
		}
	}
	return body, nil
}

func generationConfig(request model.ModelRequest, profile model.ModelProfile, id string) map[string]any {
	config := map[string]any{}
	maxOutput := profile.MaxOutputTokens
	if request.MaxOutputTokens != nil {
		maxOutput = *request.MaxOutputTokens
	}
	if maxOutput > 0 {
		config["maxOutputTokens"] = maxOutput
	}
	if request.Temperature != nil {
		config["temperature"] = *request.Temperature
	}
	if request.TopP != nil {
		config["topP"] = *request.TopP
	}
	if request.Reasoning != nil {
		effort := request.Reasoning.Effort
		if effort != "" {
			thinking := map[string]any{"includeThoughts": effort != "none"}
			if strings.HasPrefix(id, "gemini-2.5") {
				budgets := map[string]int{"none": 0, "minimal": 128, "low": 1024, "medium": 4096, "high": 8192, "xhigh": 16384, "max": 24576}
				if budget, ok := budgets[effort]; ok {
					thinking["thinkingBudget"] = budget
				}
			} else if effort != "none" {
				if effort == "xhigh" || effort == "max" {
					effort = "high"
				}
				thinking["thinkingLevel"] = strings.ToUpper(effort)
			}
			config["thinkingConfig"] = thinking
		}
	}
	return config
}

func toolChoice(choice model.ToolChoice) (map[string]any, error) {
	if choice.Named != nil {
		return map[string]any{"mode": "ANY", "allowedFunctionNames": []string{choice.Named.Name}}, nil
	}
	if choice.Mode != nil {
		switch *choice.Mode {
		case "auto":
			return map[string]any{"mode": "AUTO"}, nil
		case "none":
			return map[string]any{"mode": "NONE"}, nil
		case "required":
			return map[string]any{"mode": "ANY"}, nil
		default:
			return nil, fmt.Errorf("unsupported Gemini tool choice %q", *choice.Mode)
		}
	}
	if len(choice.Raw) != 0 {
		return nil, errors.New("Gemini requires a normalized tool choice")
	}
	return nil, nil
}

type historyEncoder struct {
	contents []content
	system   []json.RawMessage
	calls    map[string]toolCall
	group    string
}

func (h *historyEncoder) add(role, group string, parts ...json.RawMessage) {
	if len(parts) == 0 {
		return
	}
	if n := len(h.contents); n > 0 && h.contents[n-1].Role == role && h.group == group {
		h.contents[n-1].Parts = append(h.contents[n-1].Parts, parts...)
	} else {
		h.contents = append(h.contents, content{Role: role, Parts: parts})
	}
	h.group = group
}

func (h *historyEncoder) native(opaque model.ProviderContext, scope string, fallback []model.InputItem) (int, error) {
	var reply nativeTurn
	if err := json.Unmarshal(opaque.Payload, &reply); err != nil {
		return 0, errors.New("invalid Gemini continuation")
	}
	if reply.Scope != scope {
		return 0, nil
	}
	if opaque.ItemCount < 0 || opaque.ItemCount > len(fallback) || reply.Content.Role != "model" || len(reply.Content.Parts) == 0 {
		return 0, errors.New("invalid Gemini continuation history")
	}
	// Call IDs in the opaque state are local identifiers when Gemini omitted its
	// optional ID. Only actual upstream IDs are echoed in functionResponse.
	callCount := 0
	for _, raw := range reply.Content.Parts {
		var entry struct {
			FunctionCall *toolCall `json:"functionCall"`
		}
		if err := json.Unmarshal(raw, &entry); err != nil {
			return 0, errors.New("invalid Gemini continuation part")
		}
		if entry.FunctionCall == nil {
			continue
		}
		if callCount >= len(reply.CallIDs) {
			return 0, errors.New("missing Gemini continuation call ID")
		}
		h.calls[reply.CallIDs[callCount]] = *entry.FunctionCall
		callCount++
	}
	if callCount != len(reply.CallIDs) {
		return 0, errors.New("invalid Gemini continuation call ID count")
	}
	h.contents = append(h.contents, reply.Content)
	h.group = "native"
	return opaque.ItemCount, nil
}

func (h *historyEncoder) input(item model.InputItem) error {
	switch value := item.(type) {
	case model.InputMessage:
		parts, err := contentParts(value.Content.Text, value.Content.Parts)
		if err != nil {
			return err
		}
		switch wire.InlineRole(value) {
		case model.RoleSystem, model.RoleDeveloper:
			h.system = append(h.system, parts...)
		case model.RoleUser:
			h.add("user", "message", parts...)
		case model.RoleAssistant:
			h.add("model", "message", parts...)
		default:
			return fmt.Errorf("unsupported Gemini message role %q", value.Role)
		}
	case model.InputFunctionCall:
		args := json.RawMessage(strings.TrimSpace(value.Arguments))
		if len(args) == 0 {
			args = json.RawMessage("{}")
		}
		if !json.Valid(args) || args[0] != '{' {
			return errors.New("Gemini tool arguments must be a JSON object")
		}
		call := toolCall{Name: value.Name, Args: args}
		h.calls[value.CallID] = call
		h.add("model", "message", part("functionCall", call))
	case model.InputFunctionCallOutput:
		call, ok := h.calls[value.CallID]
		if !ok {
			return errors.New("Gemini tool result did not match a call")
		}
		response := map[string]any{"name": call.Name}
		if call.ID != "" {
			response["id"] = call.ID
		}
		var chunks []string
		var attachments []json.RawMessage
		if value.Output.Text != nil {
			chunks = append(chunks, *value.Output.Text)
		}
		for _, entry := range value.Output.Parts {
			switch v := entry.(type) {
			case model.InputText:
				chunks = append(chunks, v.Text)
			case model.OutputText:
				chunks = append(chunks, v.Text)
			default:
				parts, err := contentParts(nil, []model.ContentPart{entry})
				if err != nil {
					return err
				}
				attachments = append(attachments, parts...)
			}
		}
		response["response"] = map[string]string{"output": strings.Join(chunks, "\n")}
		if len(attachments) > 0 {
			response["parts"] = attachments
		}
		h.add("user", "tools", part("functionResponse", response))
	case model.InputReasoning:
		// A portable provider's reasoning is not Gemini continuation state.
	case model.UnknownInputItem:
		decoded, err := wire.DecodeInputItem(value.Raw)
		if err != nil {
			return err
		}
		if _, unknown := decoded.(model.UnknownInputItem); unknown {
			return errors.New("unsupported Gemini history item")
		}
		return h.input(decoded)
	default:
		return fmt.Errorf("unsupported Gemini input item %T", item)
	}
	return nil
}

type inlineData struct {
	MIMEType string `json:"mimeType"`
	Data     string `json:"data"`
}

func contentParts(text *string, parts []model.ContentPart) ([]json.RawMessage, error) {
	result := make([]json.RawMessage, 0, len(parts)+1)
	if text != nil {
		result = append(result, part("text", *text))
	}
	for _, entry := range parts {
		switch v := entry.(type) {
		case model.InputText:
			result = append(result, part("text", v.Text))
		case model.OutputText:
			result = append(result, part("text", v.Text))
		case model.InputImage:
			mime, data, err := imageData(v.ImageURL)
			if err != nil {
				return nil, err
			}
			result = append(result, part("inlineData", inlineData{mime, data}))
		case model.InputAudio:
			mime := model.AudioMIME(v.Format)
			if mime == "" {
				return nil, fmt.Errorf("unsupported Gemini audio format %q", v.Format)
			}
			if !validBase64(v.Data) {
				return nil, errors.New("invalid Gemini audio data")
			}
			result = append(result, part("inlineData", inlineData{mime, v.Data}))
		case model.InputVideo:
			mime := model.VideoMIME(v.Format)
			if mime == "" {
				return nil, fmt.Errorf("unsupported Gemini video format %q", v.Format)
			}
			if !validBase64(v.Data) {
				return nil, errors.New("invalid Gemini video data")
			}
			result = append(result, part("inlineData", inlineData{mime, v.Data}))
		default:
			return nil, fmt.Errorf("unsupported Gemini content part %T", entry)
		}
	}
	return result, nil
}

func imageData(value string) (string, string, error) {
	header, data, ok := strings.Cut(value, ",")
	header = strings.ToLower(header)
	mime := strings.TrimSuffix(strings.TrimPrefix(header, "data:"), ";base64")
	if !ok || !strings.HasPrefix(header, "data:image/") || !strings.HasSuffix(header, ";base64") {
		return "", "", errors.New("Gemini image input requires an inline base64 data URL")
	}
	decoded, err := url.PathUnescape(data)
	if err != nil || !validBase64(decoded) {
		return "", "", errors.New("invalid Gemini image data")
	}
	return mime, decoded, nil
}

func validBase64(value string) bool {
	if value == "" {
		return false
	}
	_, err := base64.StdEncoding.DecodeString(value)
	return err == nil
}

func part(name string, value any) json.RawMessage {
	// All callers supply validated JSON or Go values with JSON representations.
	encoded, _ := json.Marshal(map[string]any{name: value})
	return encoded
}
