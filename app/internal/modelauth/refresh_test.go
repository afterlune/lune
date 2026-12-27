package modelauth

import (
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
)

func TestSelectedChatGPTRequiresOneAvailableSelection(t *testing.T) {
	key := rand.Text()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/models" || r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("unexpected model probe")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"models":[{"slug":"first","visibility":"list"},{"slug":"chosen","visibility":"list","context_window":272000,"max_output_tokens":4096}]}`)
	}))
	defer server.Close()
	m := New(nil)
	m.openai = server.URL
	m.memory["other"] = credential{Account: Account{Kind: OpenRouter, ID: "other", Connected: true}}
	m.memory["old"] = credential{Account: Account{Kind: ChatGPT, ID: "old", Selected: "chosen"}}
	checkUnavailable := func() {
		t.Helper()
		if p, _, err := m.SelectedChatGPT(t.Context()); err == nil || p != nil {
			t.Fatal("routed to a different model or account")
		}
	}
	checkUnavailable()
	c := credential{Account: Account{Kind: ChatGPT, ID: "a", Connected: true, Models: []Model{{ID: "stale"}}}, Expiry: time.Now().Add(time.Hour), Token: key}
	m.memory["a"] = c
	checkUnavailable()
	c.Selected = "chosen"
	m.memory["a"] = c
	other := c
	other.ID = "b"
	m.memory["b"] = other
	checkUnavailable()
	delete(m.memory, "b")
	if calls.Load() != 0 {
		t.Fatal("probed before selection was unambiguous")
	}
	p, profile, err := m.SelectedChatGPT(t.Context())
	if err != nil || p == nil || p.Name() != c.providerID() || profile.Provider != p.Name() || profile.Model != c.Selected || profile.ContextWindow != 272000 || profile.MaxOutputTokens != 4096 {
		t.Fatal("selected profile did not match live catalog")
	}
	if saved := m.memory["a"]; len(saved.Models) != 1 || saved.Models[0].ID != "stale" || saved.Selected != c.Selected {
		t.Fatal("read-only probe changed saved selection or catalog")
	}
	c.Selected = "removed"
	m.memory["a"] = c
	checkUnavailable()
	c.Token = ""
	m.memory["a"] = c
	checkUnavailable()
	if calls.Load() != 2 {
		t.Fatal("unexpected catalog requests")
	}
}

func TestSelectedChatGPTRetriesOnlyLostCatalogRead(t *testing.T) {
	for _, tc := range []struct {
		name              string
		status, wantCalls int
	}{
		{"lost connection", 0, 2}, {"unauthorized", 401, 1}, {"rate limit", 429, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/models" {
					t.Error("unexpected preflight")
				}
				if calls.Add(1) == 1 {
					if tc.status == 0 {
						panic(http.ErrAbortHandler)
					}
					w.WriteHeader(tc.status)
					return
				}
				fmt.Fprint(w, `{"models":[{"slug":"chosen","visibility":"list"}]}`)
			}))
			defer server.Close()
			m := New(nil)
			m.openai = server.URL
			m.memory["a"] = credential{Account: Account{ID: "a", Kind: ChatGPT, Connected: true, Selected: "chosen"}, Token: rand.Text(), Expiry: time.Now().Add(time.Hour)}
			_, _, err := m.SelectedChatGPT(t.Context())
			if (err == nil) != (tc.status == 0) || int(calls.Load()) != tc.wantCalls {
				t.Fatalf("got %d catalog requests, error=%v", calls.Load(), err)
			}
		})
	}
}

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
