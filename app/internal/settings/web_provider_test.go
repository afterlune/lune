package settings

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestProviderReadFailureDoesNotSendAnonymousRequests(t *testing.T) {
	var calls atomic.Int32
	replacement := rand.Text()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+replacement {
			t.Error("unexpected provider credential")
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"example"}]}`))
	}))
	defer srv.Close()
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const name = "LUNE_TEST_ABSENT_ENV"
	t.Setenv(name, "  ")
	input := ProviderTestInput{Provider: "test", Protocol: "responses", BaseURL: srv.URL}
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), map[string]any{"models": map[string]any{
		"providers": map[string]any{"test": map[string]any{"protocol": input.Protocol, "baseURL": srv.URL, "apiKeyEnv": name}},
	}}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := store.TestWebProvider(t.Context(), "", input); err == nil {
		t.Fatal("tested a missing environment binding")
	}
	if _, err := store.FetchWebProviderModels(t.Context(), "", "test"); err == nil {
		t.Fatal("fetched with a missing environment binding")
	}
	input.APIKey = &replacement
	if _, err := store.TestWebProvider(t.Context(), "", input); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	input.APIKey = nil
	if _, err := store.TestWebProvider(t.Context(), "", input); err == nil {
		t.Fatal("ignored a failed store read")
	}
	if calls.Load() != 1 {
		t.Fatal("only the explicit replacement may make a request")
	}
}

func TestTestWebProviderUsesTransientCredentialsWithoutSaving(t *testing.T) {
	secret := "test-transient-key"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secret {
			t.Errorf("authorization header was not set")
		}
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"model-a","display_name":"Model A","context_window":200000,"max_output_tokens":32000,"input_modalities":["text","image"]}]}`))
	}))
	defer server.Close()
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	models, err := store.TestWebProvider(context.Background(), "", ProviderTestInput{
		Provider: "temporary", Protocol: "responses", BaseURL: server.URL + "/v1", APIKey: &secret,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 || models[0].ID != "model-a" || models[0].DisplayName != "Model A" ||
		models[0].ContextWindow != 200000 || models[0].MaxOutputTokens != 32000 || !models[0].SupportsInputImages || models[0].SupportsInputAudio {
		t.Fatalf("test result = %#v", models)
	}
	view, err := store.WebConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if len(view.SavedKeys) != 0 {
		t.Fatalf("transient credentials were persisted: %#v", view.SavedKeys)
	}
}

func TestTestWebProviderDoesNotFollowRedirects(t *testing.T) {
	targetCalled := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { targetCalled = true }))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", target.URL)
		w.WriteHeader(http.StatusFound)
	}))
	defer redirect.Close()
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	_, err = store.TestWebProvider(context.Background(), "", ProviderTestInput{Provider: "temporary", Protocol: "responses", BaseURL: redirect.URL + "/v1"})
	if err == nil {
		t.Fatal("expected redirect to be rejected")
	}
	if targetCalled {
		t.Fatal("provider test followed a redirect")
	}
}

func TestFetchWebProviderModelsDoesNotFollowRedirects(t *testing.T) {
	targetCalled := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetCalled = true
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":[{"id":"redirected"}]}`))
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", target.URL)
		w.WriteHeader(http.StatusFound)
	}))
	defer redirect.Close()
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), map[string]any{
		"models": map[string]any{
			"providers":      map[string]any{"redirect": map[string]any{"protocol": "responses", "baseURL": redirect.URL, "apiKey": "redirect-secret"}},
			"profiles":       map[string]any{"chat": map[string]any{"provider": "redirect", "model": "test-model"}},
			"defaultProfile": "chat",
		},
	}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FetchWebProviderModels(context.Background(), "", "redirect"); err == nil {
		t.Fatal("expected provider model listing to reject redirects")
	}
	if targetCalled {
		t.Fatal("provider model listing followed a redirect")
	}
}

func TestProviderOriginsUseEffectiveOrigin(t *testing.T) {
	if !sameProviderOrigin("HTTPS://Api.Example.com:443/v1", "https://api.example.com/v2") {
		t.Fatal("scheme/host casing, default port, and path should not change the origin")
	}
	if sameProviderOrigin("https://api.example.com/v1", "http://api.example.com/v1") {
		t.Fatal("HTTP and HTTPS must be different origins")
	}
	if sameProviderOrigin("https://api.example.com:443/v1", "https://api.example.com:8443/v1") {
		t.Fatal("different effective ports must be different origins")
	}
	if !providerOriginsDiffer("https://user:secret@api.example.com/v1", "https://other.example.com/v1") {
		t.Fatal("an invalid legacy source must not be treated as the same origin as a valid destination")
	}
}

func TestTestWebProviderDoesNotReuseCredentialAcrossOrigins(t *testing.T) {
	secret := "saved-provider-secret"
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secret {
			t.Errorf("saved credential was not used for the same origin")
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"same-origin-model"}]}`))
	}))
	defer first.Close()
	secondCalled := false
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondCalled = true
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer second.Close()
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), map[string]any{
		"models": map[string]any{
			"providers":      map[string]any{"test": map[string]any{"protocol": "responses", "baseURL": first.URL + "/v1", "apiKey": secret}},
			"profiles":       map[string]any{"chat": map[string]any{"provider": "test", "model": "test-model"}},
			"defaultProfile": "chat",
		},
	}, ""); err != nil {
		t.Fatal(err)
	}

	if _, err := store.TestWebProvider(context.Background(), "", ProviderTestInput{Provider: "test", Protocol: "responses", BaseURL: second.URL + "/v1"}); err == nil || err.Error() != providerOriginCredentialError {
		t.Fatalf("changed origin error = %v", err)
	}
	if secondCalled {
		t.Fatal("saved credential was sent to a changed origin")
	}
	if models, err := store.TestWebProvider(context.Background(), "", ProviderTestInput{Provider: "test", Protocol: "responses", BaseURL: first.URL + "/different-path"}); err != nil || len(models) != 1 {
		t.Fatalf("same-origin path change should reuse credentials: models=%#v err=%v", models, err)
	}
}

func TestTestWebProviderUsesEffectiveCredentialSourceForOriginChange(t *testing.T) {
	const oldEnv = "LUNE_TEST_OLD_PROVIDER_KEY"
	const newEnv = "LUNE_TEST_NEW_PROVIDER_KEY"
	t.Setenv(oldEnv, "old-environment-key")
	t.Setenv(newEnv, "new-environment-key")
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"old"}]}`))
	}))
	defer first.Close()
	targetCalled := false
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalled = true
		if r.Header.Get("Authorization") != "Bearer new-environment-key" {
			t.Errorf("authorization = %q, want the explicitly selected new environment key", r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"new"}]}`))
	}))
	defer second.Close()
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), map[string]any{
		"models": map[string]any{
			"providers":      map[string]any{"test": map[string]any{"protocol": "responses", "baseURL": first.URL, "apiKeyEnv": oldEnv}},
			"profiles":       map[string]any{"chat": map[string]any{"provider": "test", "model": "test-model"}},
			"defaultProfile": "chat",
		},
	}, ""); err != nil {
		t.Fatal(err)
	}
	newKey := "ignored-because-the-saved-environment-source-wins"
	_, err = store.TestWebProvider(context.Background(), "", ProviderTestInput{
		Provider: "test", Protocol: "responses", BaseURL: second.URL,
		APIKey: &newKey, APIKeyEnv: oldEnv,
	})
	if err == nil || err.Error() != providerOriginCredentialError {
		t.Fatalf("same-environment origin change error = %v", err)
	}
	if targetCalled {
		t.Fatal("request used the saved environment credential after a changed origin")
	}
	models, err := store.TestWebProvider(context.Background(), "", ProviderTestInput{
		Provider: "test", Protocol: "responses", BaseURL: second.URL, APIKeyEnv: newEnv,
	})
	if err != nil || len(models) != 1 || models[0].ID != "new" {
		t.Fatalf("explicit new environment test = %#v, err=%v", models, err)
	}
}

func TestProviderDefaultsRespectCredentialOrigin(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	provider := map[string]any{"protocol": "chat-completions", "apiKey": rand.Text()}
	doc := map[string]any{"models": map[string]any{"providers": map[string]any{"test": provider}}}
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), doc, ""); err != nil {
		t.Fatal(err)
	}
	_, url, _, _, err := store.resolveProviderForFetch("", "test")
	if err != nil || url != "https://api.openai.com/v1" {
		t.Fatal("test and inference endpoints differ", err)
	}
	delete(provider, "apiKey")
	provider["protocol"] = "gemini-native"
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), doc, ""); err == nil || err.Error() != providerOriginCredentialError {
		t.Fatal("reused key across default endpoints", err)
	}
}

func TestProviderReplacesRejectedCredential(t *testing.T) {
	rejected, next := rand.Text(), rand.Text()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+next {
			http.Error(w, strings.Repeat("x", 190)+rejected, http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"ok"}]}`))
	}))
	defer srv.Close()
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	provider := map[string]any{"baseURL": srv.URL, "protocol": "responses", "apiKey": rejected}
	doc := map[string]any{"models": map[string]any{"providers": map[string]any{"test": provider}}}
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), doc, ""); err != nil {
		t.Fatal(err)
	}
	checkRejected := func() {
		t.Helper()
		_, err := store.FetchWebProviderModels(t.Context(), "", "test")
		if err == nil || !strings.Contains(err.Error(), "401") || strings.Contains(err.Error(), rejected[:6]) {
			t.Fatal("expected a redacted authentication failure")
		}
	}
	checkRejected()
	if _, err := store.TestWebProvider(t.Context(), "", ProviderTestInput{Provider: "test", APIKey: &next}); err != nil {
		t.Fatal(err)
	}
	checkRejected()
	provider["apiKey"] = next
	if err := store.SaveWebConfig("", testConfigRevision(t, store, ""), doc, ""); err != nil {
		t.Fatal(err)
	}
	if list, err := store.FetchWebProviderModels(t.Context(), "", "test"); err != nil || len(list) != 1 || list[0].ID != "ok" {
		t.Fatal("replacement did not reach provider", err)
	}
}
