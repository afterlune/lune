// Package gemini adapts the native Gemini GenerateContent API to model.Provider.
package gemini

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
	wire "github.com/afterlune/lune/app/internal/host/model/transport"
)

const (
	Protocol       = "gemini-native"
	DefaultBaseURL = "https://generativelanguage.googleapis.com/v1beta"
)

type provider struct {
	name     string
	key      string
	endpoint string
	client   *http.Client
}

// Adapter registers Gemini Developer API GenerateContent with the model catalog.
func Adapter(client *http.Client) model.ProtocolAdapter {
	if client == nil {
		client = wire.NewHTTPClient()
	}
	// Gemini credentials are sent in a nonstandard header.
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return model.ProtocolAdapter{
		Protocol: Protocol, DefaultBaseURL: DefaultBaseURL,
		Capabilities: model.ProtocolCapabilities{InputAudio: true, InputVideo: true, ExtendedAudio: true, CredentialScopedContext: true},
		NewProvider: func(name string, config model.ProviderConfig) (model.Provider, error) {
			base := config.BaseURL
			if base == "" {
				base = DefaultBaseURL
			}
			endpoint, err := wire.Endpoint(base, "")
			if err != nil {
				return nil, err
			}
			parsed, _ := url.Parse(endpoint)
			if parsed.Path == "" {
				endpoint += "/v1beta"
			}
			key := strings.TrimSpace(config.APIKey)
			if key == "" {
				return nil, errors.New("Gemini Developer API requires an API key")
			}
			return &provider{name: name, key: key, endpoint: endpoint, client: &noRedirect}, nil
		},
	}
}

func (p *provider) Name() string { return p.name }

func (p *provider) CreateResponse(ctx context.Context, request model.ModelRequest, profile model.ModelProfile) (*model.ModelResponse, error) {
	return p.generate(ctx, request, profile, false, nil)
}

func (p *provider) StreamResponse(ctx context.Context, request model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	return p.generate(ctx, request, profile, true, emit)
}

var modelSegment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func (p *provider) generate(ctx context.Context, request model.ModelRequest, profile model.ModelProfile, stream bool, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	id := strings.TrimPrefix(wire.ModelID(request.Model, profile), "models/")
	if !modelSegment.MatchString(id) {
		return nil, errors.New("invalid Gemini model ID")
	}
	scope := fmt.Sprintf("%x", sha256.Sum256([]byte(p.name+"\x00"+p.endpoint+"\x00"+id+"\x00"+p.key)))
	body, err := encodeRequest(request, profile, id, scope)
	if err != nil {
		return nil, err
	}
	endpoint := p.endpoint + "/models/" + id + ":generateContent"
	accept := "application/json"
	client := p.client
	if stream {
		endpoint = p.endpoint + "/models/" + id + ":streamGenerateContent?alt=sse"
		accept = "text/event-stream"
		client = wire.StreamClient(ctx, client)
	}
	httpResponse, err := wire.PostJSON(ctx, client, endpoint, map[string]string{"x-goog-api-key": p.key, "Accept": accept}, body)
	if err != nil {
		return nil, err
	}
	if httpResponse.StatusCode < 200 || httpResponse.StatusCode >= 300 {
		payload, err := wire.ResponseBody(httpResponse)
		if err != nil {
			return nil, err
		}
		return nil, wire.HTTPStatusError(httpResponse, payload, "Gemini")
	}
	turn := newReply(id, scope, emit)
	if stream {
		defer httpResponse.Body.Close()
		err = wire.ScanSSE(ctx, httpResponse.Body, func(_ string, data string) error {
			return turn.accept([]byte(data))
		})
	} else {
		var data []byte
		data, err = wire.ResponseBody(httpResponse)
		if err == nil {
			err = turn.accept(data)
		}
	}
	if err == nil && turn.finish == "" {
		err = wire.TransportError(io.ErrUnexpectedEOF)
	}
	if err != nil {
		return turn.response, wire.AnnotateRequestError(httpResponse, err)
	}
	result, err := turn.complete()
	return result, wire.AnnotateRequestError(httpResponse, err)
}

type content struct {
	Role  string            `json:"role,omitempty"`
	Parts []json.RawMessage `json:"parts"`
}

type toolCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

type nativeTurn struct {
	Scope   string   `json:"scope"`
	Content content  `json:"content"`
	CallIDs []string `json:"call_ids,omitempty"`
}
