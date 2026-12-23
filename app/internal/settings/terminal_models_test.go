package settings

import (
	"fmt"
	"github.com/afterlune/lune/app/internal/host/model"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTerminalCatalogPages(t *testing.T) {
	for _, protocol := range []string{"anthropic-messages", "gemini-native"} {
		t.Run(protocol, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if protocol == "gemini-native" {
					if r.Header.Get("x-goog-api-key") != "secret" {
						t.Error("missing Gemini header")
					}
					if r.URL.Query().Get("pageToken") == "" {
						fmt.Fprint(w, `{"models":[{"name":"models/z","supportedGenerationMethods":["generateContent"],"inputTokenLimit":7000,"inputModalities":["audio","video"]},{"name":"models/embed","supportedGenerationMethods":["embedContent"]}],"nextPageToken":"a+b"}`)
					} else if r.URL.Query().Get("pageToken") == "a+b" {
						fmt.Fprint(w, `{"models":[{"name":"models/z"},{"name":"models/a","inputTokenLimit":128000}]}`)
					}
					return
				}
				if r.Header.Get("x-api-key") != "secret" {
					t.Error("missing Anthropic header")
				}
				if r.URL.Query().Get("after_id") == "" {
					fmt.Fprint(w, `{"data":[{"id":"z","context_window":7000}],"has_more":true,"last_id":"z"}`)
				} else if r.URL.Query().Get("after_id") == "z" {
					fmt.Fprint(w, `{"data":[{"id":"z"},{"id":"a","context_length":128000}]}`)
				}
			}))
			defer server.Close()
			var store *Store
			list, err := store.RefreshTerminalModels(t.Context(), "test", model.ProviderConfig{Protocol: protocol, APIKey: "secret", BaseURL: server.URL})
			if err != nil || len(list) != 2 || list[0].ID != "z" || list[0].ContextWindow != 7000 || list[1].ID != "a" || list[1].ContextWindow != 128000 {
				t.Fatalf("models=%v err=%v", list, err)
			}
			if protocol == "gemini-native" && (!list[0].SupportsInputAudio || !list[0].SupportsInputVideo || list[1].SupportsInputVideo) {
				t.Fatalf("media flags: %+v", list)
			}
		})
	}
}
