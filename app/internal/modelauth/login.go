package modelauth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	dynamicClientID = "dynamic_agent_client"
	planScope       = "chatgpt.tokens.use.direct"
)

type callback struct {
	code     string
	clientID string
	denied   bool
}

type Attempt struct {
	manager  *Manager
	account  credential
	url      string
	redirect string
	nonce    string
	verifier string
	server   *http.Server
	result   <-chan callback
}

func (a *Attempt) URL() string { return a.url }
func (a *Attempt) Close()      { _ = a.server.Close() }

type Pending struct{ credential credential }

func (p *Pending) Account() Account { return p.credential.Account }

func randomParameter() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func (m *Manager) Start(ctx context.Context, kind Kind, id string) (*Attempt, error) {
	if kind != ChatGPT && kind != OpenRouter {
		return nil, errors.New("unsupported model account")
	}
	c := credential{}
	if id != "" {
		if kind != ChatGPT {
			return nil, errors.New("connect OpenRouter as a new account")
		}
		m.mu.Lock()
		err := m.edit(ctx, id, func(previous *credential) error { c = *previous; return nil })
		m.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if c.ID == "" || c.Kind != kind {
			return nil, errors.New("model connection no longer exists")
		}
	} else {
		var err error
		c.ID, err = randomUUID()
		if err != nil {
			return nil, err
		}
		c.Kind = kind
	}
	state, err := randomParameter()
	if err != nil {
		return nil, err
	}
	nonce, err := randomParameter()
	if err != nil {
		return nil, err
	}
	verifier, err := randomParameter()
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(verifier))
	values := url.Values{
		"state": {state}, "code_challenge": {base64.RawURLEncoding.EncodeToString(digest[:])},
		"code_challenge_method": {"S256"},
	}
	var authorize string
	if kind == ChatGPT {
		hostID, err := m.getHostID(ctx)
		if err != nil {
			return nil, err
		}
		authorize = m.issuer + "/api/accounts/authorize"
		values.Set("response_type", "code")
		values.Set("nonce", nonce)
		values.Set("resource", m.openai)
		values.Set("scope", "openid profile email offline_access resource.invoke "+planScope)
		values.Set("ext_agent_host_id", hostID)
		if c.ClientID == "" {
			values.Set("client_id", dynamicClientID)
			values.Set("agent_name_hint", "Lune")
		} else {
			values.Set("client_id", c.ClientID)
		}
	} else {
		authorize = m.router + "/auth"
		values.Set("key_label", "Lune")
	}

	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("start browser callback: %w", err)
	}
	const path = "/auth/callback"
	host, parameter := listener.Addr().String(), "redirect_uri"
	if kind == OpenRouter {
		host = "localhost:" + fmt.Sprint(listener.Addr().(*net.TCPAddr).Port)
		parameter = "callback_url"
	}
	redirect := "http://" + host + path
	values.Set(parameter, redirect)
	results := make(chan callback, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		query := r.URL.Query()
		if r.Host != host || query.Get("state") != state {
			http.Error(w, "Does not match this Lune login. Return to Lune to retry.", http.StatusBadRequest)
			return
		}
		select {
		case results <- callback{code: query.Get("code"), clientID: query.Get("client_id"), denied: query.Get("error") != ""}:
		default:
		}
		_, _ = io.WriteString(w, "Return to Lune to finish connecting your account.")
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	return &Attempt{manager: m, account: c, url: authorize + "?" + values.Encode(), redirect: redirect,
		nonce: nonce, verifier: verifier, server: server, result: results}, nil
}

func (a *Attempt) Finish(ctx context.Context) (*Pending, error) {
	defer a.Close()
	var result callback
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result = <-a.result:
	}
	if result.denied || result.code == "" {
		return nil, errors.New("authorization was declined or returned no code")
	}
	c := a.account
	m := a.manager
	if c.Kind == ChatGPT {
		clientID := c.ClientID
		if clientID == "" {
			clientID = result.clientID
			if !strings.HasPrefix(clientID, "oaiapp_") {
				return nil, errors.New("OpenAI did not issue a client ID")
			}
		} else if result.clientID != "" && result.clientID != clientID {
			return nil, errors.New("OpenAI returned a different client registration")
		}
		token, err := m.chatGPTToken(ctx, url.Values{
			"grant_type": {"authorization_code"}, "client_id": {clientID}, "code": {result.code},
			"code_verifier": {a.verifier}, "redirect_uri": {a.redirect}, "resource": {m.openai},
		})
		if err != nil {
			return nil, err
		}
		identity, err := m.verifyIdentity(ctx, token.ID, clientID, a.nonce)
		if err != nil {
			return nil, err
		}
		if c.Subject != "" && c.Subject != identity.Subject {
			return nil, errors.New("you signed into a different ChatGPT account; add it as a new connection")
		}
		c.ClientID, c.Subject, c.Label = clientID, identity.Subject, identity.Email
		c.Scope, c.Refresh = "", ""
		if err := applyToken(&c, token); err != nil {
			return nil, err
		}
	} else {
		body, err := json.Marshal(map[string]string{"code": result.code, "code_verifier": a.verifier, "code_challenge_method": "S256"})
		if err != nil {
			return nil, err
		}
		var token struct {
			Key string `json:"key"`
		}
		if err := m.readJSON(ctx, http.MethodPost, m.router+"/api/v1/auth/keys", "application/json", bytes.NewReader(body), "", &token); err != nil {
			return nil, fmt.Errorf("exchange OpenRouter authorization: %w", err)
		}
		if token.Key == "" {
			return nil, errors.New("OpenRouter returned no API key")
		}
		c.Token, c.Label = token.Key, "OpenRouter"
	}
	models, err := m.listModels(ctx, c)
	if err != nil {
		return nil, err
	}
	c.Models, c.Connected = models, true
	return &Pending{credential: c}, nil
}

type openAIToken struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	ID      string `json:"id_token"`
	Scope   string `json:"scope"`
	Expires int64  `json:"expires_in"`
}

func applyToken(c *credential, token openAIToken) error {
	scope := token.Scope
	if scope == "" {
		scope = c.Scope
	}
	if !strings.Contains(" "+strings.Join(strings.Fields(scope), " ")+" ", " "+planScope+" ") {
		return errors.New("ChatGPT plan usage was not granted")
	}
	if token.Access == "" || token.Expires <= 0 || token.Expires > 366*24*60*60 {
		return errors.New("OpenAI returned an incomplete access token")
	}
	if token.Refresh != "" {
		c.Refresh = token.Refresh
	}
	if c.Refresh == "" {
		return errors.New("OpenAI did not grant a renewable session")
	}
	c.Token, c.Scope, c.Expiry = token.Access, scope, time.Now().Add(time.Duration(token.Expires)*time.Second)
	return nil
}

func (m *Manager) chatGPTToken(ctx context.Context, form url.Values) (openAIToken, error) {
	var token openAIToken
	err := m.readJSON(ctx, http.MethodPost, m.issuer+"/api/accounts/oauth/token", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()), "", &token)
	if err != nil {
		return token, fmt.Errorf("exchange ChatGPT authorization: %w", err)
	}
	return token, nil
}

func (m *Manager) listModels(ctx context.Context, c credential) ([]Model, error) {
	var catalog struct {
		Models []struct {
			Slug            string   `json:"slug"`
			ContextWindow   int64    `json:"context_window"`
			MaxOutputTokens int64    `json:"max_output_tokens"`
			Input           []string `json:"input_modalities"`
			Name            string   `json:"display_name"`
			Visibility      string   `json:"visibility"`
			ServiceTiers    []struct {
				ID string `json:"id"`
			} `json:"service_tiers"`
			AdditionalSpeedTiers []string `json:"additional_speed_tiers"`
		} `json:"models"`
		Data []struct {
			ID            string   `json:"id"`
			Name          string   `json:"name"`
			Parameters    []string `json:"supported_parameters"`
			ContextWindow int64    `json:"context_length"`
			TopProvider   struct {
				MaxOutputTokens int64 `json:"max_completion_tokens"`
			} `json:"top_provider"`
			Architecture struct {
				Input  []string `json:"input_modalities"`
				Output []string `json:"output_modalities"`
			} `json:"architecture"`
		} `json:"data"`
	}
	endpoint := m.openai + "/models"
	if c.Kind == OpenRouter {
		endpoint = m.router + "/api/v1/models?supported_parameters=tools"
	}
	if err := m.readJSON(ctx, http.MethodGet, endpoint, "", nil, c.Token, &catalog); err != nil {
		return nil, fmt.Errorf("list %s models: %w", c.Kind.Label(), err)
	}
	var models []Model
	for _, item := range catalog.Models {
		if item.Slug != "" && item.Visibility == "list" {
			entry := Model{ID: item.Slug, Name: item.Name, ContextWindow: max(0, item.ContextWindow), MaxOutputTokens: max(0, item.MaxOutputTokens), Images: contains(item.Input, "image")}
			for _, tier := range item.ServiceTiers {
				if tier.ID == "fast" || tier.ID == "priority" {
					entry.FastTier = tier.ID
					break
				}
			}
			if entry.FastTier == "" && contains(item.AdditionalSpeedTiers, "fast") {
				entry.FastTier = "priority"
			}
			models = append(models, entry)
		}
	}
	for _, item := range catalog.Data {
		if item.ID != "" && (len(item.Architecture.Output) == 0 || contains(item.Architecture.Output, "text")) &&
			(len(item.Parameters) == 0 || contains(item.Parameters, "tools")) {
			models = append(models, Model{ID: item.ID, Name: item.Name, ContextWindow: max(0, item.ContextWindow), MaxOutputTokens: max(0, item.TopProvider.MaxOutputTokens), Images: contains(item.Architecture.Input, "image")})
		}
	}
	if len(models) == 0 {
		return nil, errors.New("the account has no available compatible models")
	}
	seen := make(map[string]bool, len(models))
	unique := models[:0]
	for _, item := range models {
		if !seen[item.ID] {
			seen[item.ID] = true
			unique = append(unique, item)
		}
	}
	return unique, nil
}

func contains(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

func (m *Manager) revoke(ctx context.Context, c credential) error {
	if c.Refresh == "" {
		return nil
	}
	var discovery struct {
		RevocationEndpoint string `json:"revocation_endpoint"`
	}
	if err := m.readJSON(ctx, http.MethodGet, m.issuer+"/.well-known/openid-configuration", "", nil, "", &discovery); err != nil {
		return err
	}
	endpoint, err := url.Parse(discovery.RevocationEndpoint)
	issuer, issuerErr := url.Parse(m.issuer)
	if err != nil || issuerErr != nil || endpoint.Scheme != issuer.Scheme || endpoint.Host != issuer.Host ||
		endpoint.User != nil || endpoint.Fragment != "" {
		return errors.New("OpenAI returned an invalid revocation endpoint")
	}
	form := url.Values{"token": {c.Refresh}, "token_type_hint": {"refresh_token"}, "client_id": {c.ClientID}}
	return m.readJSON(ctx, http.MethodPost, endpoint.String(), "application/x-www-form-urlencoded", strings.NewReader(form.Encode()), "", nil)
}

var errServiceUnreachable = errors.New("could not reach the authorization or model service")

func (m *Manager) readJSON(ctx context.Context, method, endpoint, contentType string, body io.Reader, bearer string, result any) error {
	request, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return errors.New("could not prepare authorization service request")
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	response, err := m.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errServiceUnreachable
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("service returned HTTP %d", response.StatusCode)
	}
	if result == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 8<<20)).Decode(result); err != nil {
		return errors.New("service returned invalid JSON")
	}
	return nil
}
