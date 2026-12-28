package app

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/afterlune/lune/app/internal/bootstrap"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/settings"
	"github.com/go-keyring/keyring"
)

// Provider keys live under models.providers.<name>.apiKey or are referenced by
// apiKeyEnv. The TUI/CLI migrate keys into the platform credential store when
// available and resolve credentials only in memory for Core.
const (
	configAPIKeyField           = "apiKey"
	configAPIKeyEnvField        = "apiKeyEnv"
	configAPIKeyEncryptedField  = "apiKeyEncrypted"
	configAPIKeyKeyringRefField = "apiKeyKeyringRef"
	configKeyringService        = "lune"
	configDocumentIndent        = "  "
)

var errConfigKeyringUnavailable = errors.New("provider keyring unavailable")

type providerKeyring interface {
	Available() bool
	Get(service, account string) ([]byte, error)
	Set(service, account string, secret []byte) error
	Delete(service, account string) error
}

type systemProviderKeyring struct{}

func (systemProviderKeyring) Available() bool { return keyring.Available() }
func (systemProviderKeyring) Get(service, account string) ([]byte, error) {
	return keyring.Get(service, account)
}
func (systemProviderKeyring) Set(service, account string, secret []byte) error {
	return keyring.Set(service, account, secret)
}
func (systemProviderKeyring) Delete(service, account string) error {
	return keyring.Delete(service, account)
}

type configSecretProtection struct {
	document     []byte
	changed      bool
	createdRefs  []string
	replacedRefs []string
}

// prepareUserConfig moves provider keys out of the user config when the
// platform has a secure credential store, then returns the document Core must
// read with the keys restored in memory.
func prepareUserConfig(path string, document []byte) ([]byte, error) {
	return prepareUserConfigWithDiagnostics(path, document, os.Stderr)
}

func prepareUserConfigWithDiagnostics(path string, document []byte, diagnostics io.Writer) ([]byte, error) {
	return prepareUserConfigWithKeyringAndDiagnostics(path, document, systemProviderKeyring{}, diagnostics)
}

func prepareUserConfigWithKeyring(path string, document []byte, store providerKeyring) ([]byte, error) {
	return prepareUserConfigWithKeyringAndDiagnostics(path, document, store, os.Stderr)
}

func prepareUserConfigWithKeyringAndDiagnostics(path string, document []byte, store providerKeyring, diagnostics io.Writer) ([]byte, error) {
	preflight, err := preflightUserConfig(document, store)
	if err != nil {
		return nil, err
	}
	return persistPreparedUserConfig(path, preflight, store, diagnostics)
}

// Inspection uses exactly the execution preflight without migrating keys or
// rewriting config.json. An empty catalog may still supply runtime settings
// for a connected account.
func fileProject(path string, document []byte, store providerKeyring, diagnostics io.Writer, inspect bool) (settings.ResolvedProject, error) {
	project := settings.ResolvedProject{ProjectConfig: core.DefaultProjectConfig()}
	preflight, err := preflightUserConfig(document, store)
	if err != nil {
		return project, err
	}
	if err := json.Unmarshal(preflight.candidate, &project.ProjectConfig); err != nil {
		return project, fmt.Errorf("parse project config: %w", err)
	}
	if len(project.Models.Providers) != 0 || len(project.Models.Profiles) != 0 || project.Models.DefaultProfile != "" {
		if err := project.Validate(); err != nil {
			return project, fmt.Errorf("validate project config: %w", err)
		}
	}
	if err := bootstrap.ValidateProjectExtensions(project.ProjectConfig); err != nil {
		return project, fmt.Errorf("validate project extensions: %w", err)
	}
	if !inspect {
		_, err := persistPreparedUserConfig(path, preflight, store, diagnostics)
		return project, err
	}
	var raw struct {
		Models struct {
			Providers map[string]struct {
				APIKey, APIKeyEnv, APIKeyKeyringRef string
				APIKeyEncrypted                     []byte
			}
		}
	}
	if err := json.Unmarshal(document, &raw); err != nil {
		return project, err
	}
	project.Sources = settings.ModelSources{Profiles: map[string]string{}, Providers: map[string]settings.ProviderSource{}}
	for id := range project.Models.Profiles {
		project.Sources.Profiles[id] = "config.json"
	}
	for name := range project.Models.Providers {
		fields := raw.Models.Providers[name]
		credential := "none"
		switch {
		case fields.APIKey != "":
			credential = "config.json"
		case fields.APIKeyEnv != "":
			credential = "environment"
		case len(fields.APIKeyEncrypted) > 0:
			credential = "encrypted file"
		case fields.APIKeyKeyringRef != "":
			credential = "keyring"
		}
		project.Sources.Providers[name] = settings.ProviderSource{Scope: "config.json", Credential: credential}
	}
	return project, nil
}

type userConfigPreflight struct {
	environmentKeys map[string]string
	document        []byte
	candidate       []byte
}

func preflightUserConfig(document []byte, store providerKeyring) (userConfigPreflight, error) {
	environmentKeys, err := readConfigEnvironmentKeys(document)
	if err != nil {
		return userConfigPreflight{}, err
	}
	candidate, changed, err := revealConfigSecrets(document, store, environmentKeys)
	if err != nil {
		return userConfigPreflight{}, err
	}
	if !changed {
		candidate = document
	}
	return userConfigPreflight{
		environmentKeys: environmentKeys, document: document,
		candidate: candidate,
	}, nil
}

func persistPreparedUserConfig(path string, preflight userConfigPreflight, store providerKeyring, diagnostics io.Writer) ([]byte, error) {
	stored := preflight.document
	protection, err := protectConfigSecrets(preflight.document, store)
	if err != nil {
		return nil, err
	}
	writeConfig := protection.changed
	if protection.changed {
		stored = protection.document
	}
	if writeConfig {
		if err := writeUserConfig(path, stored); err != nil {
			deleteConfigKeyringRefs(store, protection.createdRefs)
			return nil, fmt.Errorf("write protected config: %w", err)
		}
		deleteConfigKeyringRefs(store, protection.replacedRefs)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, fmt.Errorf("restrict config permissions: %w", err)
	}
	if hasPlaintextConfigSecrets(stored) {
		if diagnostics != nil {
			_, _ = fmt.Fprintf(diagnostics, "warning: %s stores provider API keys in plain text; %s\n",
				path, configProtectionHint())
		}
	}

	revealed, revealedChanged, err := revealConfigSecrets(stored, store, preflight.environmentKeys)
	if err != nil {
		return nil, err
	}
	if revealedChanged {
		return revealed, nil
	}
	return stored, nil
}

// configProtectionHint explains what protects the keys on this platform.
func configProtectionHint() string {
	if settings.SecretsProtected() {
		return "keep only files you trust in this directory"
	}
	if runtime.GOOS == "linux" {
		return "Linux Secret Service is unavailable or could not store the key; use apiKeyEnv for environment-provided keys, or keep this file private"
	}
	return "use apiKeyEnv for environment-provided keys, or keep this file private"
}

// Keep the destination inside the protected value. A config edit can
// change an endpoint without providing the authority to reuse its key.
type providerSecret struct {
	Origin string
	Key    string
}

func fileOrigin(fields map[string]json.RawMessage) (string, error) {
	var protocol, base string
	if raw := fields["protocol"]; raw != nil && json.Unmarshal(raw, &protocol) != nil {
		return "", errors.New("invalid provider protocol")
	}
	if raw := fields["baseURL"]; raw != nil && json.Unmarshal(raw, &base) != nil {
		return "", errors.New("invalid provider URL")
	}
	origin, ok := settings.ProviderOrigin(settings.ProviderURL(protocol, base))
	if !ok {
		return "", errors.New("a valid provider URL is required to bind the credential")
	}
	return origin, nil
}

func bindProviderKey(fields map[string]json.RawMessage, key string) ([]byte, error) {
	origin, err := fileOrigin(fields)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(key) == "" {
		return nil, errors.New("provider credential cannot be blank")
	}
	return json.Marshal(providerSecret{Origin: origin, Key: key})
}

func restoreProviderKey(fields map[string]json.RawMessage, data []byte) error {
	origin, err := fileOrigin(fields)
	if err != nil {
		return err
	}
	var saved providerSecret
	if json.Unmarshal(data, &saved) != nil || saved.Origin != origin || strings.TrimSpace(saved.Key) == "" {
		return errors.New("cannot verify the saved credential for this provider URL; enter a new apiKey or replace the saved credential with apiKeyEnv")
	}
	fields[configAPIKeyField], err = json.Marshal(saved.Key)
	return err
}

// protectConfigSecrets removes plaintext provider keys when a secure store is
// available. A failed Secret Service write leaves the original document intact
// so startup can continue with the existing plaintext fallback and warning.
func protectConfigSecrets(document []byte, store providerKeyring) (configSecretProtection, error) {
	if settings.SecretsProtected() {
		protected, changed, err := mapConfigProviders(document, func(fields map[string]json.RawMessage) (bool, error) {
			raw, ok := fields[configAPIKeyField]
			if !ok {
				return false, nil
			}
			var key string
			if err := json.Unmarshal(raw, &key); err != nil {
				return false, fmt.Errorf("read apiKey: %w", err)
			}
			if key == "" {
				return false, nil
			}
			bound, err := bindProviderKey(fields, key)
			if err != nil {
				return false, err
			}
			encrypted, err := settings.ProtectSecret(string(bound))
			if err != nil {
				return false, fmt.Errorf("encrypt apiKey: %w", err)
			}
			encoded, err := json.Marshal(encrypted)
			if err != nil {
				return false, err
			}
			fields[configAPIKeyEncryptedField] = encoded
			delete(fields, configAPIKeyKeyringRefField)
			delete(fields, configAPIKeyField)
			return true, nil
		})
		return configSecretProtection{document: protected, changed: changed}, err
	}
	if runtime.GOOS != "linux" || store == nil || !hasPlaintextConfigSecrets(document) || !store.Available() {
		return configSecretProtection{}, nil
	}

	createdRefs := make([]string, 0)
	replacedRefs := make([]string, 0)
	protected, changed, err := mapConfigProviders(document, func(fields map[string]json.RawMessage) (bool, error) {
		raw, ok := fields[configAPIKeyField]
		if !ok {
			return false, nil
		}
		var key string
		if err := json.Unmarshal(raw, &key); err != nil {
			return false, fmt.Errorf("read apiKey: %w", err)
		}
		if key == "" {
			return false, nil
		}

		reference, err := newConfigKeyringReference()
		if err != nil {
			return false, fmt.Errorf("create keyring reference: %w", err)
		}
		bound, err := bindProviderKey(fields, key)
		if err != nil {
			return false, err
		}
		if err := store.Set(configKeyringService, reference, bound); err != nil {
			return false, fmt.Errorf("%w: %v", errConfigKeyringUnavailable, err)
		}
		createdRefs = append(createdRefs, reference)

		if oldRaw, ok := fields[configAPIKeyKeyringRefField]; ok {
			var oldReference string
			if err := json.Unmarshal(oldRaw, &oldReference); err != nil {
				return false, fmt.Errorf("read apiKeyKeyringRef: %w", err)
			}
			if oldReference != "" && oldReference != reference {
				replacedRefs = append(replacedRefs, oldReference)
			}
		}
		encoded, err := json.Marshal(reference)
		if err != nil {
			return false, err
		}
		fields[configAPIKeyKeyringRefField] = encoded
		delete(fields, configAPIKeyEncryptedField)
		delete(fields, configAPIKeyField)
		return true, nil
	})
	if err != nil {
		deleteConfigKeyringRefs(store, createdRefs)
		if errors.Is(err, errConfigKeyringUnavailable) {
			return configSecretProtection{}, nil
		}
		return configSecretProtection{}, err
	}
	return configSecretProtection{
		document: protected, changed: changed,
		createdRefs: createdRefs, replacedRefs: replacedRefs,
	}, nil
}

func newConfigKeyringReference() (string, error) {
	var random [24]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(random[:]), nil
}

func deleteConfigKeyringRefs(store providerKeyring, references []string) {
	if store == nil {
		return
	}
	for _, reference := range references {
		_ = store.Delete(configKeyringService, reference)
	}
}

// revealConfigSecrets resolves provider keys only in the document handed to Core.
// References that cannot be resolved are errors, never empty API keys.
func revealConfigSecrets(document []byte, store providerKeyring, environmentKeys map[string]string) ([]byte, bool, error) {
	return mapConfigProviders(document, func(fields map[string]json.RawMessage) (bool, error) {
		if raw, ok := fields[configAPIKeyEnvField]; ok {
			var name string
			if err := json.Unmarshal(raw, &name); err != nil {
				return false, fmt.Errorf("read apiKeyEnv: %w", err)
			}
			key, ok := environmentKeys[name]
			if !ok {
				return false, fmt.Errorf("apiKeyEnv %q was not resolved", name)
			}
			encoded, err := json.Marshal(key)
			if err != nil {
				return false, err
			}
			fields[configAPIKeyField] = encoded
			delete(fields, configAPIKeyEnvField)
			return true, nil
		}
		// An explicit replacement also repairs an unreadable or unbound entry.
		if raw, ok := fields[configAPIKeyField]; ok {
			var key string
			if err := json.Unmarshal(raw, &key); err != nil {
				return false, fmt.Errorf("read apiKey: %w", err)
			}
			if key != "" {
				if strings.TrimSpace(key) == "" {
					return false, errors.New("provider credential cannot be blank")
				}
				_, encrypted := fields[configAPIKeyEncryptedField]
				_, reference := fields[configAPIKeyKeyringRefField]
				delete(fields, configAPIKeyEncryptedField)
				delete(fields, configAPIKeyKeyringRefField)
				return encrypted || reference, nil
			}
		}
		if raw, ok := fields[configAPIKeyEncryptedField]; ok {
			var encrypted []byte
			if err := json.Unmarshal(raw, &encrypted); err != nil {
				return false, fmt.Errorf("read apiKeyEncrypted: %w", err)
			}
			data, err := settings.UnprotectSecret(encrypted)
			if err != nil {
				return false, fmt.Errorf("decrypt apiKey: %w", err)
			}
			delete(fields, configAPIKeyEncryptedField)
			return true, restoreProviderKey(fields, []byte(data))
		}
		if raw, ok := fields[configAPIKeyKeyringRefField]; ok {
			var reference string
			if err := json.Unmarshal(raw, &reference); err != nil {
				return false, fmt.Errorf("read apiKeyKeyringRef: %w", err)
			}
			if reference == "" {
				return false, errors.New("apiKeyKeyringRef is empty")
			}
			if store == nil {
				return false, errors.New("resolve apiKey: Linux Secret Service is unavailable")
			}
			secret, err := store.Get(configKeyringService, reference)
			if err != nil {
				return false, fmt.Errorf("resolve apiKey from Linux Secret Service: %w", err)
			}
			delete(fields, configAPIKeyKeyringRefField)
			return true, restoreProviderKey(fields, secret)
		}
		return false, nil
	})
}

// hasPlaintextConfigSecrets reports whether any provider still stores a plain
// text key.
func hasPlaintextConfigSecrets(document []byte) bool {
	found := false
	_, _, err := mapConfigProviders(document, func(fields map[string]json.RawMessage) (bool, error) {
		raw, ok := fields[configAPIKeyField]
		if !ok {
			return false, nil
		}
		var key string
		if json.Unmarshal(raw, &key) == nil && key != "" {
			found = true
		}
		return false, nil
	})
	return err == nil && found
}

// mapConfigProviders rewrites every models.providers entry mutate changes and
// returns the re-encoded document.
func mapConfigProviders(document []byte, mutate func(map[string]json.RawMessage) (bool, error)) ([]byte, bool, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(document, &root); err != nil {
		return nil, false, fmt.Errorf("parse config document: %w", err)
	}
	models := map[string]json.RawMessage{}
	if raw, ok := root["models"]; ok {
		if err := json.Unmarshal(raw, &models); err != nil {
			return nil, false, fmt.Errorf("parse models: %w", err)
		}
	}
	providers := map[string]json.RawMessage{}
	if raw, ok := models["providers"]; ok {
		if err := json.Unmarshal(raw, &providers); err != nil {
			return nil, false, fmt.Errorf("parse providers: %w", err)
		}
	}

	changed := false
	for name, raw := range providers {
		fields := map[string]json.RawMessage{}
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, false, fmt.Errorf("parse provider %q: %w", name, err)
		}
		providerChanged, err := mutate(fields)
		if err != nil {
			return nil, false, fmt.Errorf("provider %q: %w", name, err)
		}
		if !providerChanged {
			continue
		}
		encoded, err := json.Marshal(fields)
		if err != nil {
			return nil, false, err
		}
		providers[name] = encoded
		changed = true
	}
	if !changed {
		return nil, false, nil
	}

	encodedProviders, err := json.Marshal(providers)
	if err != nil {
		return nil, false, err
	}
	models["providers"] = encodedProviders
	encodedModels, err := json.Marshal(models)
	if err != nil {
		return nil, false, err
	}
	root["models"] = encodedModels
	encodedRoot, err := json.MarshalIndent(root, "", configDocumentIndent)
	if err != nil {
		return nil, false, err
	}
	return append(encodedRoot, '\n'), true, nil
}

// writeUserConfig replaces the config atomically so a crash cannot truncate it.
func writeUserConfig(path string, document []byte) error {
	directory := filepath.Dir(path)
	temp, err := os.CreateTemp(directory, ".config-*.json")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(document); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempPath, path)
}
