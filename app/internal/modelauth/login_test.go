package modelauth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/settings"
	codingtools "github.com/afterlune/lune/app/tools"
)

type testAccountStore struct {
	mu        sync.Mutex
	records   map[string][]byte
	host      string
	noStorage bool
}

func (s *testAccountStore) ModelAccountIDs(context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for id := range s.records {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}

func (s *testAccountStore) ModelAccountHostID(_ context.Context, candidate string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.host == "" {
		s.host = candidate
	}
	return s.host, nil
}

func (s *testAccountStore) EditModelAccount(_ context.Context, id string, edit func([]byte) ([]byte, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := edit(s.records[id])
	if err != nil {
		return err
	}
	if s.noStorage && len(data) > 0 {
		return settings.ErrModelAccountStorageUnavailable
	}
	if len(data) > 0 {
		s.records[id] = data
	} else {
		delete(s.records, id)
	}
	return nil
}

func signIdentity(t *testing.T, key *rsa.PrivateKey, issuer, nonce, subject string) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"iss": issuer, "nonce": nonce, "aud": "oaiapp_fixture", "sub": subject,
		"email": "fixture@example.test", "exp": time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.RawURLEncoding.EncodeToString
	token := encode([]byte(`{"alg":"RS256","kid":"fixture"}`)) + "." + encode(payload)
	digest := sha256.Sum256([]byte(token))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return token + "." + encode(signature)
}

func callbackRequest(t *testing.T, attempt *Attempt, clientID, state, deny string) int {
	t.Helper()
	values := url.Values{"state": {state}, "client_id": {clientID}, "code": {"test-code"}}
	if deny != "" {
		values.Set("error", deny)
	}
	response, err := http.Get(attempt.redirect + "?" + values.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)
	return response.StatusCode
}

func TestTerminalModelConnections(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, kind := range []Kind{ChatGPT, OpenRouter} {
		t.Run(string(kind), func(t *testing.T) {
			key, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				t.Fatal(err)
			}
			var freshClient string
			var loginQuery url.Values
			var identityToken string
			var refreshed, revoked, runs atomic.Int32
			var quota atomic.Bool
			var omitScope bool
			var firstCacheKey, firstSessionID, firstThreadID string
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/.well-known/jwks.json":
					fmt.Fprintf(w, `{"keys":[{"kid":"fixture","kty":"RSA","n":"%s","e":"AQAB"}]}`, base64.RawURLEncoding.EncodeToString(key.N.Bytes()))
				case "/.well-known/openid-configuration":
					fmt.Fprintf(w, `{"revocation_endpoint":%q}`, server.URL+"/revoke")
				case "/revoke":
					_ = r.ParseForm()
					if r.Form.Get("token") != "refreshed-credential" {
						t.Error("unexpected token used for revocation")
					}
					revoked.Add(1)
				case "/api/accounts/oauth/token":
					_ = r.ParseForm()
					if r.Form.Get("client_id") != "oaiapp_fixture" {
						t.Error("expected issued client ID")
					}
					if r.Form.Get("grant_type") == "refresh_token" {
						refreshed.Add(1)
						fmt.Fprint(w, `{"access_token":"refreshed-bearer","refresh_token":"refreshed-credential","expires_in":1200}`)
						return
					}
					digest := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
					if base64.RawURLEncoding.EncodeToString(digest[:]) != loginQuery.Get("code_challenge") ||
						r.Form.Get("redirect_uri") != loginQuery.Get("redirect_uri") {
						t.Error("PKCE or redirect mismatch")
					}
					scope := planScope
					if omitScope {
						scope = ""
					}
					fmt.Fprintf(w, `{"access_token":"first-bearer","refresh_token":"first-refresh","scope":%q,"expires_in":1200,"id_token":%q}`, scope, identityToken)
				case "/api/v1/auth/keys":
					var body map[string]string
					_ = json.NewDecoder(r.Body).Decode(&body)
					digest := sha256.Sum256([]byte(body["code_verifier"]))
					if body["code"] != "test-code" || base64.RawURLEncoding.EncodeToString(digest[:]) != loginQuery.Get("code_challenge") {
						t.Error("OpenRouter PKCE mismatch")
					}
					fmt.Fprint(w, `{"key":"router-key"}`)
				case "/v1/models":
					if r.Header.Get("Authorization") != "Bearer first-bearer" {
						t.Error("missing catalog bearer")
					}
					fmt.Fprint(w, `{"models":[{"slug":"fixture-model","display_name":"Fixture","visibility":"list","service_tiers":[{"id":"priority","name":"Fast"}]},{"slug":"hidden","visibility":"hide"}]}`)
				case "/api/v1/models":
					if r.Header.Get("Authorization") != "Bearer router-key" {
						t.Error("missing OpenRouter key")
					}
					fmt.Fprint(w, `{"data":[{"id":"fixture-model","name":"Fixture","supported_parameters":["tools"]}]}`)
				case "/v1/responses", "/api/v1/responses":
					var body struct {
						Store          *bool
						Stream         bool
						Input          json.RawMessage
						ServiceTier    string `json:"service_tier"`
						PromptCacheKey string `json:"prompt_cache_key"`
						Tools          []struct {
							Type       string
							Name       string
							Strict     *bool
							Parameters struct {
								Properties map[string]json.RawMessage
								Required   []string
							}
						}
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					expected := "Bearer router-key"
					if kind == ChatGPT {
						expected = "Bearer refreshed-bearer"
						if body.Store == nil || *body.Store {
							t.Error("subscription responses must be stateless")
						}
					}
					for _, tool := range body.Tools {
						if kind == ChatGPT && tool.Type == "function" && (tool.Strict == nil || *tool.Strict) {
							fmt.Fprint(w, "data: {\"type\":\"error\",\"code\":\"invalid_function_parameters\"}\n\n")
							return
						}
						if tool.Name == "command" {
							if _, ok := tool.Parameters.Properties["background"]; !ok || slices.Contains(tool.Parameters.Required, "background") {
								t.Error("the optional background argument must be preserved")
							}
							if kind == OpenRouter && (tool.Strict == nil || !*tool.Strict) {
								t.Error("OpenRouter tool settings changed")
							}
						}
					}
					if !body.Stream || r.Header.Get("Authorization") != expected {
						t.Error("invalid inference request")
					}
					isInference := len(body.Input) > 0 && string(body.Input) != "null"
					if kind == ChatGPT && isInference {
						if body.PromptCacheKey == "" || r.Header.Get("session-id") == "" ||
							r.Header.Get("thread-id") == "" || r.Header.Get("x-client-request-id") != r.Header.Get("thread-id") {
							t.Errorf("missing ChatGPT cache affinity: body=%+v headers=%#v", body, r.Header)
						}
						if firstCacheKey == "" {
							firstCacheKey, firstSessionID, firstThreadID = body.PromptCacheKey, r.Header.Get("session-id"), r.Header.Get("thread-id")
						} else if body.PromptCacheKey != firstCacheKey || r.Header.Get("session-id") != firstSessionID || r.Header.Get("thread-id") != firstThreadID {
							t.Errorf("cache identity changed across tool rounds: key=%q session=%q thread=%q", body.PromptCacheKey, r.Header.Get("session-id"), r.Header.Get("thread-id"))
						}
					} else if kind == OpenRouter && isInference && (body.PromptCacheKey != "" || r.Header.Get("session-id") != "" || r.Header.Get("thread-id") != "") {
						t.Errorf("OpenRouter received OpenAI cache fields: key=%q headers=%#v", body.PromptCacheKey, r.Header)
					}
					w.Header().Set("Content-Type", "text/event-stream")
					if quota.Load() {
						fmt.Fprint(w, "data: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"subscription_sharing_usage_limit_exceeded\"}}}\n\n")
						return
					}
					if want := map[Kind]string{ChatGPT: "priority", OpenRouter: ""}[kind]; body.ServiceTier != want {
						t.Errorf("inference tier = %q, want %q", body.ServiceTier, want)
					}
					output := `[{"type":"function_call","call_id":"read-1","name":"read_file","arguments":"{\"path\":\"example.txt\"}"}]`
					if runs.Add(1) > 1 {
						if !strings.Contains(string(body.Input), "fixture text") {
							t.Error("Core did not send the tool output")
						}
						output = `[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done"}]}]`
					}
					fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":%s}}\n\n", output)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			store := &testAccountStore{records: make(map[string][]byte)}
			settingsDir := t.TempDir()
			if runtime.GOOS == "linux" {
				t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(settingsDir, "unavailable-bus"))
			}
			makeManager := func() *Manager {
				t.Helper()
				manager := New(nil)
				manager.store, manager.openai, manager.issuer, manager.router = store, server.URL+"/v1", server.URL, server.URL
				if runtime.GOOS == "linux" {
					persisted, err := settings.Open(filepath.Join(settingsDir, "settings.db"))
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = persisted.Close() })
					manager.store = persisted
				}
				return manager
			}
			manager := makeManager()
			signIn := func(id string, deny string) (*Pending, error) {
				attempt, err := manager.Start(ctx, kind, id)
				if err != nil {
					t.Fatal(err)
				}
				defer attempt.Close()
				authorize, err := url.Parse(attempt.URL())
				if err != nil {
					t.Fatal(err)
				}
				loginQuery = authorize.Query()
				if callbackRequest(t, attempt, "", "bad-state", "") != http.StatusBadRequest {
					t.Fatal("mismatched state accepted")
				}
				if kind == ChatGPT {
					want := dynamicClientID
					if id != "" {
						want = "oaiapp_fixture"
					}
					if loginQuery.Get("client_id") != want || loginQuery.Get("ext_agent_host_id") == "" {
						t.Fatal("incorrect client or host ID")
					}
					freshClient = "oaiapp_fixture"
					identityToken = signIdentity(t, key, server.URL, loginQuery.Get("nonce"), "fixture-subject")
				}
				if callbackRequest(t, attempt, freshClient, loginQuery.Get("state"), deny) != http.StatusOK {
					t.Fatal("callback rejected")
				}
				return attempt.Finish(ctx)
			}
			if _, err := signIn("", "access_denied"); err == nil {
				t.Fatal("denied consent succeeded")
			}
			pending, err := signIn("", "")
			if err != nil {
				t.Fatal(err)
			}
			if kind == ChatGPT {
				pending.credential.Expiry = time.Now().Add(-time.Minute)
			}
			account, saved, err := manager.Save(ctx, pending, "fixture-model")
			if err != nil || !saved {
				t.Fatalf("save model account: saved=%v, err=%v", saved, err)
			}

			manager = makeManager()
			accounts, err := manager.Accounts(ctx)
			if err != nil || len(accounts) != 1 {
				t.Fatalf("connection after restart: %v, %v", accounts, err)
			}
			if kind == ChatGPT {
				omitScope = true
				if _, err := signIn(account.ID, ""); err == nil || !strings.Contains(err.Error(), "plan usage was not granted") {
					t.Fatalf("reconnect inherited a previous scope: %v", err)
				}
			}
			project := core.DefaultProjectConfig()
			manager.Apply(&project.Models, accounts, false)
			workspace := t.TempDir()
			if err := os.WriteFile(filepath.Join(workspace, "example.txt"), []byte("fixture text"), 0600); err != nil {
				t.Fatal(err)
			}
			toolset, err := codingtools.NewToolset(codingtools.ToolsetOptions{Workspace: workspace, BuiltIns: codingtools.BuiltInToolsAll})
			if err != nil {
				t.Fatal(err)
			}
			defer toolset.Close(context.Background())
			client, err := core.New(core.Config{Workspace: workspace, ProjectConfig: &project,
				Tools:            toolset.Registrations(),
				ProtocolAdapters: []model.ProtocolAdapter{manager.Adapter()}, Logger: slog.New(slog.DiscardHandler)})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close(context.Background())
			session, err := client.CreateSession(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := client.ModelSupportsFastMode(account.ProfileID(account.Selected)); got != (kind == ChatGPT) {
				t.Fatalf("Fast capability = %v for %s", got, kind)
			}
			session.Settings.FastMode = true
			if err := client.SetSessionSettings(ctx, session.ID, session.Settings); err != nil {
				t.Fatal(err)
			}
			input, err := core.NewTaskInput("Read example.txt")
			if err != nil {
				t.Fatal(err)
			}
			result, err := client.RunTask(ctx, core.TaskRequest{SessionID: session.ID, Input: input})
			if err != nil || result.Status != core.TaskCompleted || !strings.Contains(string(result.Response), "Done") {
				t.Fatalf("tool execution did not complete: %v, %v", result.Status, err)
			}
			if kind == ChatGPT {
				if refreshed.Load() != 1 {
					t.Fatal("rotated refresh token was not reused")
				}
				quota.Store(true)
				provider, err := manager.Adapter().NewProvider(account.providerID(), project.Models.Providers[account.providerID()])
				if err != nil {
					t.Fatal(err)
				}
				_, err = provider.CreateResponse(ctx, model.ModelRequest{}, model.ModelProfile{Model: "fixture-model"})
				var failure *model.RequestError
				if !errors.As(err, &failure) || failure.Category != model.ErrorQuota || failure.Retryable() {
					t.Fatalf("quota classification: %v", err)
				}
			}
			if _, err := manager.Logout(ctx, account.ID); err != nil {
				t.Fatal(err)
			}
			if kind == ChatGPT && revoked.Load() != 1 {
				t.Fatal("remote session was not revoked")
			}
			if _, err := manager.accessToken(ctx, account.ID, kind); err == nil {
				t.Fatal("signed-out token remains usable")
			}
		})
	}
}

func TestModelLoginCancellationAndSessionOnlyStorage(t *testing.T) {
	manager := New(nil)
	ctx, cancel := context.WithCancel(context.Background())
	attempt, err := manager.Start(ctx, OpenRouter, "")
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := attempt.Finish(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel result: %v", err)
	}

	manager.store = &testAccountStore{records: make(map[string][]byte), noStorage: true}
	pending := &Pending{credential: credential{
		Account: Account{ID: "session", Kind: OpenRouter, Connected: true, Models: []Model{{ID: "known"}}}, Token: "fixture",
	}}
	if _, saved, err := manager.Save(context.Background(), pending, "known"); saved || err != nil {
		t.Fatalf("session-only connection: %v, %v", saved, err)
	}
	if token, _ := manager.accessToken(context.Background(), "session", OpenRouter); token != "fixture" {
		t.Fatal("session-only token was lost")
	}
}

func TestChatGPTAccountPromptCacheCapabilitiesAndToolInput(t *testing.T) {
	provider := &accountProvider{kind: ChatGPT}
	capabilities := provider.PromptCacheCapabilities(model.ModelProfile{Model: "gpt-6-luna"})
	if !capabilities.Key || !capabilities.SessionAffinity || !capabilities.AppendOnlyTools {
		t.Fatalf("ChatGPT cache capabilities = %#v", capabilities)
	}
	if got := provider.PromptCacheCapabilities(model.ModelProfile{Model: "gpt-5.5"}); got != (model.PromptCacheCapabilities{Key: true, SessionAffinity: true}) {
		t.Fatalf("older ChatGPT model capabilities = %+v", got)
	}
	if got := (&accountProvider{kind: OpenRouter}).PromptCacheCapabilities(model.ModelProfile{Model: "gpt-6"}); got != (model.PromptCacheCapabilities{}) {
		t.Fatalf("compatible account capabilities = %+v", got)
	}
	additional := model.InputAdditionalTools{
		Role: model.RoleDeveloper,
		Tools: []model.ResponseTool{model.FunctionTool{
			Name: "read_file", Parameters: json.RawMessage(`{"type":"object"}`),
		}},
	}
	for _, item := range []model.InputItem{additional, &additional} {
		adapted := chatGPTInput(model.NewResponseInputItems(item))
		tool := adapted.Items[0].(model.InputAdditionalTools).Tools[0].(model.FunctionTool)
		if tool.Strict == nil || *tool.Strict || additional.Tools[0].(model.FunctionTool).Strict != nil {
			t.Fatalf("additional tool strict = %#v, want false on the wire without changing history", tool.Strict)
		}
	}
}
