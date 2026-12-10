// Package modelauth manages model credentials for the Lune terminal application.
package modelauth

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/afterlune/lune/internal/settings"
)

type Kind string

const (
	ChatGPT    Kind = "chatgpt"
	OpenRouter Kind = "openrouter"

	ChatGPTUsageURL   = "https://chatgpt.com/settings/usage"
	OpenRouterKeysURL = "https://openrouter.ai/settings/keys"
)

func (k Kind) Label() string {
	if k == ChatGPT {
		return "ChatGPT plan"
	}
	return "OpenRouter balance"
}

type Model struct {
	ID       string
	Name     string
	FastTier string `json:",omitempty"`
}

type Account struct {
	ID                 string
	Kind               Kind
	Label              string
	Models             []Model
	Selected           string
	Connected          bool
	SpeedCatalogLoaded bool `json:",omitempty"`
}

type credential struct {
	Account
	ClientID string
	Subject  string
	Token    string
	Refresh  string
	Expiry   time.Time
	Scope    string
}

type accountStore interface {
	ModelAccountIDs(context.Context) ([]string, error)
	ModelAccountHostID(context.Context, string) (string, error)
	EditModelAccount(context.Context, string, func([]byte) ([]byte, error)) error
}

type Manager struct {
	store      accountStore
	mu         sync.Mutex
	memory     map[string]credential
	hostID     string
	client     *http.Client
	openai     string
	issuer     string
	router     string
	webSockets chatGPTSocketPool
}

func New(store *settings.Store) *Manager {
	manager := &Manager{
		memory: make(map[string]credential),
		client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: rejectRedirect},
		openai: "https://api.openai.com/v1", issuer: "https://auth.openai.com", router: "https://openrouter.ai",
	}
	if store != nil {
		manager.store = store
	}
	return manager
}

func rejectRedirect(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }

func (m *Manager) getHostID(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.hostID == "" {
		id, err := randomUUID()
		if err != nil {
			return "", err
		}
		m.hostID = "urn:uuid:" + id
	}
	if m.store != nil {
		return m.store.ModelAccountHostID(ctx, m.hostID)
	}
	return m.hostID, nil
}

func randomUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

func (m *Manager) Accounts(ctx context.Context) ([]Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ids []string
	if m.store != nil {
		var err error
		ids, err = m.store.ModelAccountIDs(ctx)
		if err != nil {
			return nil, err
		}
	}
	var extra []string
	for id := range m.memory {
		if !slices.Contains(ids, id) {
			extra = append(extra, id)
		}
	}
	slices.Sort(extra)
	var accounts []Account
	var readErr error
	for _, id := range append(ids, extra...) {
		var account Account
		err := m.edit(ctx, id, func(c *credential) error { account = c.Account; return nil })
		if err != nil {
			readErr = errors.Join(readErr, err)
			continue
		}
		if account.ID != "" {
			accounts = append(accounts, account)
		}
	}
	return accounts, readErr
}

// RefreshSpeedCatalog fills in tier metadata for older saved ChatGPT
// connections. The cached catalog remains usable if the refresh is unavailable.
func (m *Manager) RefreshSpeedCatalog(ctx context.Context, account Account) Account {
	if account.Kind != ChatGPT || !account.Connected || account.SpeedCatalogLoaded {
		return account
	}
	token, err := m.accessToken(ctx, account.ID, ChatGPT)
	if err != nil {
		return account
	}
	models, err := m.listModels(ctx, credential{Account: account, Token: token})
	if err != nil {
		return account
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_ = m.edit(ctx, account.ID, func(saved *credential) error {
		if !saved.Connected || saved.Token != token {
			return nil
		}
		if !saved.SpeedCatalogLoaded {
			tiers := make(map[string]string, len(models))
			for _, model := range models {
				tiers[model.ID] = model.FastTier
			}
			saved.Models = slices.Clone(saved.Models)
			for i := range saved.Models {
				saved.Models[i].FastTier = tiers[saved.Models[i].ID]
			}
			saved.SpeedCatalogLoaded = true
		}
		account = saved.Account
		return nil
	})
	return account
}

// edit requires m.mu. Persistent edits serialize rotating refreshes across processes.
func (m *Manager) edit(ctx context.Context, id string, fn func(*credential) error) error {
	if previous, inMemory := m.memory[id]; inMemory || m.store == nil {
		if err := fn(&previous); err != nil {
			return err
		}
		if previous.ID != "" {
			m.memory[id] = previous
		}
		return nil
	}
	return m.store.EditModelAccount(ctx, id, func(raw []byte) ([]byte, error) {
		var c credential
		if len(raw) != 0 && json.Unmarshal(raw, &c) != nil {
			return raw, errors.New("could not read the saved model connection")
		}
		before, err := json.Marshal(c)
		if err != nil {
			return nil, err
		}
		if err := fn(&c); err != nil {
			return raw, err
		}
		after, err := json.Marshal(c)
		if string(before) == string(after) {
			return raw, err
		}
		if c.ID == "" {
			return nil, nil
		}
		return after, err
	})
}

func (m *Manager) Save(ctx context.Context, pending *Pending, modelID string) (Account, bool, error) {
	c := pending.credential
	if !slices.ContainsFunc(c.Models, func(model Model) bool { return model.ID == modelID }) {
		return Account{}, false, errors.New("choose a model from the connected account")
	}
	c.Selected = modelID
	m.mu.Lock()
	defer m.mu.Unlock()
	var hadPersistentRecord bool
	err := m.edit(ctx, c.ID, func(old *credential) error {
		hadPersistentRecord = old.ID != "" && m.memory[c.ID].ID == ""
		if c.Kind == ChatGPT && old.ID != "" && (old.Subject != c.Subject || old.ClientID != c.ClientID) {
			return errors.New("ChatGPT returned a different account registration")
		}
		*old = c
		return nil
	})
	if !hadPersistentRecord && errors.Is(err, settings.ErrModelAccountStorageUnavailable) {
		m.memory[c.ID] = c
		return c.Account, false, nil
	}
	return c.Account, m.store != nil && m.memory[c.ID].ID == "", err
}

func (m *Manager) accessToken(ctx context.Context, id string, kind Kind) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var token string
	err := m.edit(ctx, id, func(c *credential) error {
		if c.Kind != kind || !c.Connected || c.Token == "" {
			return errors.New("model account is disconnected; reconnect with /login")
		}
		if c.Kind == ChatGPT && time.Until(c.Expiry) <= time.Minute {
			updated, err := m.chatGPTToken(ctx, url.Values{
				"grant_type": {"refresh_token"}, "client_id": {c.ClientID},
				"refresh_token": {c.Refresh}, "resource": {m.openai},
			})
			if err != nil {
				return fmt.Errorf("ChatGPT session could not renew; reconnect with /login: %w", err)
			}
			if err := applyToken(c, updated); err != nil {
				return err
			}
		}
		token = c.Token
		return nil
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

// Logout retains the ChatGPT registration for reconnect, but removes usable credentials.
func (m *Manager) Logout(ctx context.Context, id string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var notice string
	clear := func(c *credential) error {
		if !c.Connected {
			return nil
		}
		if c.Kind == ChatGPT {
			revokeCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
			err := m.revoke(revokeCtx, *c)
			if err != nil && revokeCtx.Err() == nil {
				err = m.revoke(revokeCtx, *c)
			}
			cancel()
			if err != nil {
				notice = "Signed out locally. Remote revocation could not be confirmed. Manage access at " + ChatGPTUsageURL
			}
		} else {
			notice = "Signed out locally. Revoke the OpenRouter key at " + OpenRouterKeysURL
		}
		c.Token, c.Refresh, c.Scope = "", "", ""
		c.Expiry = time.Time{}
		c.Connected = false
		return nil
	}
	err := m.edit(ctx, id, clear)
	return notice, err
}
