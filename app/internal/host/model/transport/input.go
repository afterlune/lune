package modeltransport

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
)

const (
	RuntimePrefix  = "[Runtime context]\n"
	GuidancePrefix = "[Instructions]\n"
	CommandPrefix  = "[Command]\n"
)

// InlineRole keeps turn-specific context in chronological order on protocols
// that would otherwise move every developer message to the system prefix.
func InlineRole(msg model.InputMessage) model.Role {
	if msg.Role == model.RoleDeveloper && msg.Content.Text != nil {
		text := *msg.Content.Text
		if strings.HasPrefix(text, RuntimePrefix) || strings.HasPrefix(text, GuidancePrefix) || strings.HasPrefix(text, CommandPrefix) {
			return model.RoleUser
		}
	}
	return msg.Role
}

func ModelID(requestModel string, profile model.ModelProfile) string {
	if requestModel != "" {
		return requestModel
	}
	return profile.Model
}

func DecodeInputItem(data json.RawMessage) (model.InputItem, error) {
	encoded := make([]byte, 0, len(data)+2)
	encoded = append(encoded, '[')
	encoded = append(encoded, data...)
	encoded = append(encoded, ']')
	var input model.ResponseInput
	if err := json.Unmarshal(encoded, &input); err != nil {
		return nil, err
	}
	if len(input.Items) != 1 {
		return nil, fmt.Errorf("expected one input item, got %d", len(input.Items))
	}
	return input.Items[0], nil
}

// OfficialEndpoint checks the HTTPS origin, independent of provider aliases.
func OfficialEndpoint(endpoint, host string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && u.Scheme == "https" && u.User == nil &&
		(strings.EqualFold(u.Host, host) || strings.EqualFold(u.Host, host+":443"))
}

// Endpoint validates a base URL before appending the protocol's endpoint path.
func Endpoint(baseURL, suffix string) (string, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || strings.TrimSpace(baseURL) != baseURL {
		return "", fmt.Errorf("baseURL must be an http or https URL without userinfo, query or fragment")
	}
	baseURL = strings.TrimRight(baseURL, "/")
	if !strings.HasSuffix(baseURL, suffix) {
		baseURL += suffix
	}
	return baseURL, nil
}
