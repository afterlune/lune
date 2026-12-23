package modelauth

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
)

func TestMissingSelectedModelNeverRoutesToFirst(t *testing.T) {
	a := Account{ID: "one", Kind: ChatGPT, Connected: true, Selected: "removed", Models: []Model{{ID: "other", Name: "Other"}}}
	var cfg model.Config
	New(nil).Apply(&cfg, []Account{a}, false)
	if cfg.DefaultProfile != a.ProfileID("removed") || !cfg.Profiles[cfg.DefaultProfile].Unavailable || cfg.Profiles[a.ProfileID("other")].DisplayName != "Other" {
		t.Fatalf("invalid catalog: %+v", cfg.Profiles)
	}
}

func TestRefreshModelsReplacesOrderedAccountCatalog(t *testing.T) {
	for _, kind := range []Kind{ChatGPT, OpenRouter} {
		t.Run(string(kind), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer token" {
					t.Error("missing authorization")
				}
				if calls.Add(1) == 2 {
					fmt.Fprint(w, `{"data":[]}`)
					return
				}
				if kind == ChatGPT {
					fmt.Fprint(w, `{"models":[{"slug":"z","visibility":"list","service_tiers":[{"id":"fast"}]},{"slug":"a","visibility":"list"},{"slug":"z","visibility":"list"}]}`)
				} else {
					fmt.Fprint(w, `{"data":[{"id":"z"},{"id":"a"},{"id":"z"}]}`)
				}
			}))
			defer server.Close()
			m := New(nil)
			m.openai = server.URL
			m.router = server.URL
			a := Account{ID: "test", Connected: true, Selected: "a", Kind: kind, Models: []Model{{ID: "old"}, {ID: "a"}}}
			m.memory[a.ID] = credential{Account: a, Token: "token", Expiry: time.Now().Add(time.Hour)}
			if err := m.RefreshModels(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			if err := m.RefreshModels(t.Context(), a); err == nil {
				t.Fatal("accepted empty list")
			}
			saved := m.memory[a.ID]
			if calls.Load() != 2 || len(saved.Models) != 2 || saved.Models[0].ID != "z" || saved.Models[1].ID != "a" || saved.Selected != "a" {
				t.Fatalf("unexpected models: %v", saved.Models)
			}
			if kind == ChatGPT && saved.Models[0].FastTier != "fast" {
				t.Fatal("speed metadata lost")
			}
		})
	}
}
