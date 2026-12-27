package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
)

const providerModelsResponseLimit = 4 << 20

const providerOriginCredentialError = "Provider URL origin changed; enter a new API key or environment variable, or explicitly clear the saved credential."

type ProviderModelInfo struct {
	ID                  string `json:"id"`
	DisplayName         string `json:"displayName,omitempty"`
	ContextWindow       int64  `json:"contextWindow,omitempty"`
	MaxOutputTokens     int64  `json:"maxOutputTokens,omitempty"`
	SupportsInputImages bool   `json:"supportsInputImages,omitempty"`
	SupportsInputAudio  bool   `json:"supportsInputAudio,omitempty"`
	SupportsInputVideo  bool   `json:"supportsInputVideo,omitempty"`
}

type rawProviderModel struct {
	OutputModalities []string `json:"output_modalities"`
	Parameters       []string `json:"supported_parameters"`
	Methods          []string `json:"supportedGenerationMethods"`
	InputLimit       int64    `json:"inputTokenLimit"`
	OutputLimit      int64    `json:"outputTokenLimit"`

	ID                   string   `json:"id"`
	DisplayName          string   `json:"display_name"`
	DisplayNameCamel     string   `json:"displayName"`
	Name                 string   `json:"name"`
	ContextWindow        int64    `json:"context_window"`
	ContextLength        int64    `json:"context_length"`
	ContextWindowCamel   int64    `json:"contextWindow"`
	MaxOutputTokens      int64    `json:"max_output_tokens"`
	MaxOutputTokensCamel int64    `json:"maxOutputTokens"`
	MaxTokens            int64    `json:"max_tokens"`
	InputModalities      []string `json:"input_modalities"`
	InputModalitiesCamel []string `json:"inputModalities"`
}

type ProviderTestInput struct {
	Provider  string
	Protocol  string
	BaseURL   string
	APIKey    *string
	APIKeyEnv string
}

func (s *Store) TestWebProvider(ctx context.Context, scope string, input ProviderTestInput) ([]ProviderModelInfo, error) {
	if ctx == nil {
		return nil, errors.New("request context is required")
	}
	if len(input.Provider) > 120 || len(input.BaseURL) > 2048 || len(input.APIKeyEnv) > 128 {
		return nil, errors.New("provider test input is too long")
	}
	protocol, baseURL, apiKey, apiKeyEnv := "", "", "", ""
	if strings.TrimSpace(input.Provider) != "" {
		var err error
		protocol, baseURL, apiKey, apiKeyEnv, err = s.resolveProviderForFetch(scope, input.Provider)
		// A new draft may be tested before saving. A storage or decryption
		// failure must never be treated as a new, unauthenticated provider.
		if err != nil && !errors.Is(err, errProviderNotSaved) {
			return nil, err
		}
	}
	newAPIKey := input.APIKey != nil && input.APIKeyEnv == ""
	newAPIKeyEnv := input.APIKeyEnv != "" && input.APIKeyEnv != apiKeyEnv
	if input.BaseURL != "" && providerOriginsDiffer(baseURL, input.BaseURL) &&
		(apiKey != "" || apiKeyEnv != "") && !newAPIKey && !newAPIKeyEnv {
		return nil, errors.New(providerOriginCredentialError)
	}
	if input.Protocol != "" {
		protocol = input.Protocol
	}
	if input.BaseURL != "" {
		baseURL = strings.TrimSpace(input.BaseURL)
	}
	if input.APIKey != nil {
		apiKey = *input.APIKey
	}
	if input.APIKeyEnv != "" {
		if len(input.APIKeyEnv) > 128 || !validEnvironmentVariableName(input.APIKeyEnv) {
			return nil, errors.New("invalid provider environment variable name")
		}
		value, ok := os.LookupEnv(input.APIKeyEnv)
		if !ok || strings.TrimSpace(value) == "" {
			return nil, errors.New("provider environment variable is not set")
		}
		apiKey = value
	} else if input.APIKey == nil && apiKeyEnv != "" && strings.TrimSpace(apiKey) == "" {
		return nil, errors.New("provider environment variable is not set")
	}
	if len(apiKey) > 16*1024 {
		return nil, errors.New("provider credential is too long")
	}
	if protocol != "responses" && protocol != "chat-completions" && protocol != "anthropic-messages" && protocol != "gemini-native" {
		return nil, errors.New("unsupported provider protocol")
	}
	baseURL = ProviderURL(protocol, baseURL)
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return nil, errors.New("use a valid HTTP or HTTPS provider URL without embedded credentials or a fragment")
	}
	client := providerHTTPClient()
	return fetchModelsFromEndpoint(ctx, client, protocol, baseURL, apiKey)
}

func providerHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 12 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("provider redirects are not followed")
		},
	}
}

// ProviderOrigin compares credential destinations by scheme, hostname and effective port.
func ProviderOrigin(baseURL string) (string, bool) {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || parsed.Host == "" || parsed.User != nil {
		return "", false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return "", false
	}
	port := parsed.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return scheme + "://" + net.JoinHostPort(host, port), true
}

func sameProviderOrigin(left, right string) bool {
	leftOrigin, leftOK := ProviderOrigin(left)
	rightOrigin, rightOK := ProviderOrigin(right)
	return leftOK && rightOK && leftOrigin == rightOrigin
}

func providerOriginsDiffer(left, right string) bool {
	leftOrigin, leftOK := ProviderOrigin(left)
	rightOrigin, rightOK := ProviderOrigin(right)
	if !leftOK || !rightOK {
		return strings.TrimSpace(left) != strings.TrimSpace(right)
	}
	return leftOrigin != rightOrigin
}

func validEnvironmentVariableName(value string) bool {
	if value == "" || !((value[0] >= 'A' && value[0] <= 'Z') || (value[0] >= 'a' && value[0] <= 'z') || value[0] == '_') {
		return false
	}
	for i := 1; i < len(value); i++ {
		ch := value[i]
		if !((ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '_') {
			return false
		}
	}
	return true
}

func candidateModelListURLs(protocol, baseURL string) []string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		return nil
	}
	if protocol == "anthropic-messages" {
		if strings.HasSuffix(trimmed, "/v1") {
			return []string{trimmed + "/models"}
		}
		return []string{trimmed + "/v1/models"}
	}
	urls := []string{trimmed + "/models"}
	if !strings.HasSuffix(trimmed, "/v1") {
		urls = append(urls, trimmed+"/v1/models")
	}
	return urls
}

var errProviderNotSaved = errors.New("provider is not saved in settings yet; save it first")

func (s *Store) resolveProviderForFetch(scope, providerName string) (protocol, baseURL, apiKey, apiKeyEnv string, err error) {
	name := strings.TrimSpace(providerName)
	if name == "" {
		return "", "", "", "", errors.New("provider name is required")
	}
	project, _, err := s.EffectiveWebConfig(scope)
	if err != nil {
		return "", "", "", "", err
	}
	provider, ok := project.Models.Providers[name]
	if !ok {
		return "", "", "", "", errProviderNotSaved
	}
	return provider.Protocol, ProviderURL(provider.Protocol, provider.BaseURL), provider.APIKey, project.Sources.Providers[name].env, nil
}

func (s *Store) FetchWebProviderModels(ctx context.Context, scope, providerName string) ([]ProviderModelInfo, error) {
	protocol, baseURL, apiKey, env, err := s.resolveProviderForFetch(scope, providerName)
	if err != nil {
		return nil, err
	}
	if env != "" && strings.TrimSpace(apiKey) == "" {
		return nil, errors.New("provider environment variable is not set")
	}
	return fetchModelsFromEndpoint(ctx, providerHTTPClient(), protocol, baseURL, apiKey)
}

func fetchModelsFromEndpoint(ctx context.Context, client *http.Client, protocol, baseURL, apiKey string) ([]ProviderModelInfo, error) {
	models, err := fetchOrderedModels(ctx, client, protocol, baseURL, apiKey)
	sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })
	return models, err
}

func fetchOrderedModels(ctx context.Context, client *http.Client, protocol, baseURL, apiKey string) ([]ProviderModelInfo, error) {
	urls := candidateModelListURLs(protocol, baseURL)
	if len(urls) == 0 {
		return nil, errors.New("provider baseURL is required")
	}

	var lastErr error
	seen := map[string]bool{}
	var out []ProviderModelInfo
	for idx, base := range urls {
		endpoint := base
		cursors := map[string]bool{}
		for {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
			if err != nil {
				return nil, errors.New("invalid provider model list URL")
			}
			req.Header.Set("Accept", "application/json")
			if protocol == "anthropic-messages" {
				req.Header.Set("anthropic-version", "2023-06-01")
				if apiKey != "" {
					req.Header.Set("x-api-key", apiKey)
				}
			} else if protocol == "gemini-native" {
				if apiKey != "" {
					req.Header.Set("x-goog-api-key", apiKey)
				}
			} else if apiKey != "" {
				req.Header.Set("Authorization", "Bearer "+apiKey)
			}

			resp, err := client.Do(req)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				// A transport error may include the full URL and pagination token.
				lastErr = errors.New("provider model request failed")
				if len(cursors) > 0 {
					return nil, lastErr
				}
				break
			}
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, providerModelsResponseLimit+1))
			_ = resp.Body.Close()
			if readErr != nil || len(body) > providerModelsResponseLimit {
				return nil, errors.New("could not read complete provider model list")
			}
			if resp.StatusCode == http.StatusNotFound && idx+1 < len(urls) && len(cursors) == 0 {
				lastErr = fmt.Errorf("provider returned HTTP %d", resp.StatusCode)
				break
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				// Error bodies can echo credentials, including partial values.
				return nil, fmt.Errorf("provider returned HTTP %d", resp.StatusCode)
			}

			var parsed struct {
				Next   string             `json:"nextPageToken"`
				More   bool               `json:"has_more"`
				Last   string             `json:"last_id"`
				Data   []rawProviderModel `json:"data"`
				Models []rawProviderModel `json:"models"`
			}
			if err := json.Unmarshal(body, &parsed); err != nil {
				return nil, fmt.Errorf("parse provider models JSON: %w", err)
			}

			addModel := func(item rawProviderModel, fallbackNameAsID bool) {
				id := strings.TrimSpace(item.ID)
				if id == "" && fallbackNameAsID {
					id = strings.TrimSpace(item.Name)
				}
				if len(item.OutputModalities) > 0 && !slices.Contains(item.OutputModalities, "text") || len(item.Parameters) > 0 && !slices.Contains(item.Parameters, "tools") {
					return
				}
				if protocol == "gemini-native" {
					if len(item.Methods) > 0 && !slices.Contains(item.Methods, "generateContent") {
						return
					}
					id = strings.TrimPrefix(id, "models/")
					item.ContextWindow = item.InputLimit
					item.MaxOutputTokens = item.OutputLimit
				}
				if id == "" {
					return
				}
				if seen[id] {
					return
				}
				display := strings.TrimSpace(item.DisplayName)
				if display == "" {
					display = strings.TrimSpace(item.DisplayNameCamel)
				}
				if display == "" {
					display = strings.TrimSpace(item.Name)
				}
				ctxWin := item.ContextWindow
				if ctxWin == 0 {
					ctxWin = item.ContextWindowCamel
				}
				if ctxWin <= 0 {
					ctxWin = max(0, item.ContextLength)
				}
				maxOut := item.MaxOutputTokens
				if maxOut == 0 {
					maxOut = item.MaxOutputTokensCamel
				}
				if maxOut == 0 {
					maxOut = item.MaxTokens
				}
				modalities := item.InputModalities
				if len(modalities) == 0 {
					modalities = item.InputModalitiesCamel
				}
				var supportsImg, supportsAudio, supportsVideo bool
				for _, m := range modalities {
					switch strings.ToLower(strings.TrimSpace(m)) {
					case "image", "images", "vision":
						supportsImg = true
					case "audio":
						supportsAudio = true
					case "video":
						supportsVideo = true
					}
				}
				if ctxWin < 0 || maxOut < 0 {
					return
				}
				if protocol == "gemini-native" && display == item.Name {
					display = id
				}
				seen[id] = true
				out = append(out, ProviderModelInfo{
					ID:                  id,
					DisplayName:         display,
					ContextWindow:       ctxWin,
					MaxOutputTokens:     maxOut,
					SupportsInputImages: supportsImg,
					SupportsInputAudio:  supportsAudio,
					SupportsInputVideo:  supportsVideo,
				})
			}
			for _, item := range parsed.Data {
				addModel(item, false)
			}
			for _, item := range parsed.Models {
				addModel(item, true)
			}
			key, cursor := "pageToken", parsed.Next
			if protocol == "anthropic-messages" && parsed.More {
				key, cursor = "after_id", parsed.Last
				if cursor == "" {
					return nil, errors.New("missing model list cursor")
				}
			}
			if cursor == "" {
				return out, nil
			}
			if cursors[cursor] || len(cursors) >= 100 {
				return nil, errors.New("incomplete provider model list")
			}
			cursors[cursor] = true
			// Never follow a server-supplied URL with credentials.
			next := *req.URL
			q := next.Query()
			q.Set(key, cursor)
			next.RawQuery = q.Encode()
			endpoint = next.String()
		}
	}
	return nil, lastErr
}
