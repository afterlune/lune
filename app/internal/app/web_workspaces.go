package app

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	modeladapters "github.com/afterlune/lune/app/adapters/model"
	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/extensions/rpc/runtimehost"
	sandboxexec "github.com/afterlune/lune/app/extensions/sandbox/executor"
	"github.com/afterlune/lune/app/extensions/subagent"
	workspacefs "github.com/afterlune/lune/app/extensions/workspace"
	"github.com/afterlune/lune/app/internal/bootstrap"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/modelauth"
	"github.com/afterlune/lune/app/internal/ptyterm"
	"github.com/afterlune/lune/app/internal/settings"
	"github.com/afterlune/lune/app/internal/slashcmd"
)

var errWebConfigRequired = errors.New("configure a model provider and default model in Settings before opening a workspace")
var errWebWorkspaceBusy = errors.New("workspace has running or queued work; retry after it finishes")

type webWorkspace struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

type webWorkspaceEntry struct {
	retryWorkers *sqlite.Store
	attached     int // direct client handles, guarded by lifecycleMu
	workspace    webWorkspace
	info         os.FileInfo
	project      core.ProjectConfig
	core         *core.Core
	mcp          *bootstrap.Runtime
	host         *runtimehost.Server
	closing      bool
	reloadError  string
	// A pending candidate leaves the entire live configuration unchanged.
	configPending bool
	// stale means the active Core does not yet reflect the saved configuration.
	// reloadError is set when applying it failed. Guarded by webWorkspaces.mu.
	stale bool
}

type webWorkspaceRecovery struct {
	path  string
	error string
}

type webWorkspaces struct {
	terminalPreferences bool
	accounts            *modelauth.Manager
	token               string
	diagnostics         io.Writer
	initial             string
	store               *settings.Store
	sharedState         bool
	newCore             func(core.Config) (*core.Core, error)

	lifecycleMu     sync.Mutex
	mu              sync.Mutex
	closing         bool
	needsSetup      bool
	pendingInitial  string
	order           []string
	entries         map[string]*webWorkspaceEntry
	recoveries      map[string]webWorkspaceRecovery
	activeTerminals map[ptyterm.Session]string
	idleReloads     map[string]bool
}

type webWorkspaceView struct {
	ID               string                            `json:"id"`
	Path             string                            `json:"path"`
	Name             string                            `json:"name"`
	LastSessionID    string                            `json:"lastSessionId"`
	CreatedAt        int64                             `json:"createdAt"`
	UpdatedAt        int64                             `json:"updatedAt"`
	LastOpenedAt     int64                             `json:"lastOpenedAt"`
	Sessions         []settings.WorkspaceSessionRecord `json:"sessions"`
	ConfigStale      bool                              `json:"configStale,omitempty"`
	ConfigError      string                            `json:"configError,omitempty"`
	RecoveryRequired bool                              `json:"recoveryRequired,omitempty"`
}

func coreHasPendingWork(ctx context.Context, client *core.Core) (bool, error) {
	if client == nil {
		return false, nil
	}
	snapshots, err := client.ListSessionTaskSnapshots(ctx)
	if err != nil {
		return false, err
	}
	for _, snapshot := range snapshots {
		if snapshot.Status == core.TaskRunning || snapshot.Status == core.TaskQueued ||
			snapshot.Status == core.TaskPaused || snapshot.QueueCount > 0 {
			return true, nil
		}
	}
	return len(client.ActiveTasks()) > 0, nil
}

func workspaceHasPendingWork(client *core.Core) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return coreHasPendingWork(ctx, client)
}

func (s *webWorkspaces) recordRecovery(workspaceID, path string, err error) {
	if strings.TrimSpace(workspaceID) == "" {
		return
	}
	message := "workspace could not be reopened"
	if err != nil {
		message = err.Error()
	}
	s.mu.Lock()
	if s.recoveries == nil {
		s.recoveries = make(map[string]webWorkspaceRecovery)
	}
	s.recoveries[workspaceID] = webWorkspaceRecovery{path: path, error: message}
	s.mu.Unlock()
}

func (s *webWorkspaces) clearRecovery(workspaceID string) {
	s.mu.Lock()
	delete(s.recoveries, workspaceID)
	s.mu.Unlock()
}

func (s *webWorkspaces) open(path string) (webWorkspace, error) {
	return s.openWithOptions(path, true)
}

func (s *webWorkspaces) openWithOptions(path string, touch bool) (webWorkspace, error) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	ws, entry, err := s.openLocked(path, touch)
	if err != nil {
		return webWorkspace{}, err
	}
	if entry != nil && s.store != nil {
		_, _ = s.syncEntrySessions(context.Background(), entry)
	}
	return ws, nil
}

func (s *webWorkspaces) openLocked(path string, touch bool) (webWorkspace, *webWorkspaceEntry, error) {
	return s.openLockedWithProject(path, touch, nil)
}

func (s *webWorkspaces) openLockedWithProject(path string, touch bool, override *core.ProjectConfig) (webWorkspace, *webWorkspaceEntry, error) {
	if s.store == nil {
		return webWorkspace{}, nil, errors.New("web settings store is unavailable")
	}
	if !filepath.IsAbs(path) {
		return webWorkspace{}, nil, errors.New("workspace must be an absolute directory path")
	}
	canonical, err := workspacefs.CanonicalPath(path)
	if err != nil {
		return webWorkspace{}, nil, err
	}
	for _, component := range strings.Split(filepath.ToSlash(canonical), "/") {
		if strings.EqualFold(component, ".lune") {
			return webWorkspace{}, nil, errors.New("cannot open a Lune state directory as a workspace")
		}
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return webWorkspace{}, nil, err
	}
	if !info.IsDir() {
		return webWorkspace{}, nil, errors.New("workspace must be a directory")
	}

	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return webWorkspace{}, nil, errors.New("workspace host is shutting down")
	}
	for _, id := range s.order {
		existing := s.entries[id]
		if existing == nil {
			continue
		}
		if os.SameFile(existing.info, info) {
			ws := existing.workspace
			delete(s.recoveries, ws.ID)
			s.mu.Unlock()
			if touch {
				_ = s.store.SelectWorkspace(ws.ID)
			}
			return ws, existing, nil
		}
		if existing.workspace.Path == canonical {
			s.mu.Unlock()
			return webWorkspace{}, nil, errors.New("the open workspace directory was replaced")
		}
	}
	s.mu.Unlock()

	projectConfig, configured, err := s.projectFor(canonical)
	if err != nil {
		return webWorkspace{}, nil, err
	}
	if override != nil {
		projectConfig = *override
		configured = true
	}
	if !configured {
		s.mu.Lock()
		if s.pendingInitial == "" {
			s.pendingInitial = canonical
		}
		s.needsSetup = true
		s.mu.Unlock()
		return webWorkspace{}, nil, errWebConfigRequired
	}

	stateDir, err := workspacefs.StateDir(canonical)
	if err != nil {
		return webWorkspace{}, nil, err
	}
	if stateInfo, lstatErr := os.Lstat(stateDir); lstatErr == nil && (!stateInfo.IsDir() || stateInfo.Mode()&os.ModeSymlink != 0) {
		return webWorkspace{}, nil, errors.New("workspace state directory must be a real directory")
	} else if lstatErr != nil && !errors.Is(lstatErr, os.ErrNotExist) {
		return webWorkspace{}, nil, lstatErr
	}

	toolchainRoots, err := workspaceToolchainRoots(s.store, canonical)
	if err != nil {
		return webWorkspace{}, nil, err
	}

	helperPath := findSandboxHelper()
	coreCfg := core.Config{
		Workspace:            canonical,
		StateDir:             stateDir,
		ExclusiveState:       !s.sharedState,
		Logger:               slog.Default(),
		PersonalInstructions: hostPersonalInstructions(projectMCPServers(projectConfig), true),
		ProjectConfig:        &projectConfig,
		ProtocolAdapters:     modeladapters.Adapters(),
		CommandExecutor:      sandboxexec.SandboxedCommandExecutor{HelperPath: helperPath},
		Require:              map[string][]core.Capability{"exec.command": {"sandbox-policy"}},
	}
	if s.accounts != nil {
		coreCfg.ProtocolAdapters = append(coreCfg.ProtocolAdapters, s.accounts.Adapter())
	}
	newCore := s.newCore
	var sqlStore *sqlite.Store
	var mcpRT *bootstrap.Runtime
	var client *core.Core
	if newCore == nil {
		sqlStore, err = sqlite.Open(context.Background(), stateDir, sqlite.Options{Exclusive: coreCfg.ExclusiveState})
		if err != nil {
			return webWorkspace{}, nil, err
		}
		if s.accounts != nil {
			logFile, logErr := newRotatingLogWriter(filepath.Join(stateDir, "logs", "tui.log"), tuiLogMaxBytes, tuiLogBackupCount)
			if logErr != nil {
				_ = sqlStore.Close()
				return webWorkspace{}, nil, logErr
			}
			defer func() {
				if client == nil {
					_ = logFile.Close()
				}
			}()
			coreCfg.Logger = slog.New(slog.NewTextHandler(logFile, nil))
			coreCfg.ShutdownHooks = append(coreCfg.ShutdownHooks, ext.ShutdownHook{Name: "workspace.log", Close: func(context.Context) error { return logFile.Close() }})
		}
		coreCfg.SessionStore = sqlStore.Session()
		if coreCfg.WorkspaceCoordinator == nil {
			coreCfg.WorkspaceCoordinator = sqlStore
		}
		coreCfg.LeaseGuard = sqlStore
		coreCfg.ShutdownHooks = append(coreCfg.ShutdownHooks, sqlStore.ShutdownHook())
		mcpRT, err = bootstrap.New(bootstrap.Config{
			Config:                coreCfg,
			CommandToolchainPaths: toolchainRoots,
			SandboxHelperPath:     helperPath,
		})
		if err != nil {
			_ = sqlStore.Close()
			return webWorkspace{}, nil, err
		}
		client = mcpRT.Core
	} else {
		client, err = newCore(coreCfg)
		if err != nil {
			return webWorkspace{}, nil, err
		}
	}
	initialPerm := core.PermissionWorkspace
	if savedPerm, ok, permErr := s.store.LoadWorkspacePermissionMode(canonical); permErr == nil && ok {
		if parsed, parseErr := slashcmd.ParsePermissionMode(savedPerm); parseErr == nil {
			initialPerm = parsed
		}
	}
	if err := client.SetPermissionMode(initialPerm); err != nil {
		_ = client.Close(context.Background())
		return webWorkspace{}, nil, err
	}
	var mcpCtrl runtimehost.Options
	prefs, err := s.store.WorkspaceDefaults(canonical, !s.terminalPreferences)
	if err != nil {
		_ = client.Close(context.Background())
		return webWorkspace{}, nil, err
	}
	mcpCtrl.Preferences = &runtimehost.SessionPreferences{
		Load: func() (core.SessionSettings, string, error) {
			last, err := prefs.Load()
			if err != nil {
				return core.SessionSettings{}, "", err
			}
			choice, notice := settings.ResolveDraft(last, client.ListModelProfiles(), client.DefaultModelProfile())
			draft, err := choice.Draft()
			return draft, notice, err
		},
		Save: func(profile, effort string) error {
			if profile != "" {
				return prefs.SelectModel(profile)
			}
			return prefs.SetEffort(effort)
		},
	}
	if mcpRT != nil {
		mcpCtrl.MCP = mcpRT
		mcpCtrl.Commands = mcpRT
	}
	host, err := runtimehost.NewWithOptions(client, s.token, mcpCtrl)
	if err != nil {
		_ = client.Close(context.Background())
		return webWorkspace{}, nil, err
	}
	if mcpRT != nil {
		enableCoreIntegrations(mcpRT, coreCfg, s.diagnostics)
	}

	rec, err := s.store.EnsureWorkspace(canonical, touch)
	if err != nil {
		_ = host.Shutdown(context.Background())
		_ = client.Close(context.Background())
		return webWorkspace{}, nil, err
	}

	ws := webWorkspace{ID: rec.ID, Path: canonical}
	entry := &webWorkspaceEntry{workspace: ws, info: info, project: projectConfig, core: client, mcp: mcpRT, host: host}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		_ = host.Shutdown(context.Background())
		_ = client.Close(context.Background())
		return webWorkspace{}, nil, errors.New("workspace host is shutting down")
	}
	if s.entries == nil {
		s.entries = make(map[string]*webWorkspaceEntry)
	}
	s.entries[ws.ID] = entry
	delete(s.recoveries, ws.ID)
	s.order = append(s.order, ws.ID)
	if touch || s.initial == "" {
		s.initial = ws.ID
	}
	s.needsSetup = false
	s.mu.Unlock()

	if s.accounts != nil {
		// Reconcile durable work when this workspace is activated. The normal
		// session open checks ownership, identity and pending approvals.
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		entry.retryWorkers = sqlStore
		if err := entry.restoreWorkers(ctx); err != nil {
			coreCfg.Logger.Warn("worker recovery pending", "error", err)
		}
		rows, listErr := client.ListSessionTaskSnapshots(ctx)
		if listErr != nil {
			coreCfg.Logger.Warn("cannot inspect queued work on activation", "error", listErr)
		}
		for _, row := range rows {
			if row.Status != core.TaskQueued {
				continue
			}
			handle, openErr := client.OpenSessionRuntime(ctx, row.SessionID)
			if openErr != nil {
				coreCfg.Logger.Warn("cannot claim queued work", "session_id", row.SessionID, "error", openErr)
				continue
			}
			_ = handle.Close(context.Background())
		}
	}
	_ = s.store.TouchWorkspace(canonical)
	_ = s.store.SaveWebConnection("local", canonical, filepath.Base(canonical), nil, false)
	return ws, entry, nil
}

func (s *webWorkspaces) syncEntrySessions(ctx context.Context, entry *webWorkspaceEntry) ([]settings.WorkspaceSessionRecord, error) {
	if s.store == nil || entry == nil || entry.core == nil {
		return []settings.WorkspaceSessionRecord{}, nil
	}
	syncCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var taskBySession map[string]core.SessionTaskSnapshot
	var syncedRecords []settings.WorkspaceSessionRecord
	err := s.store.SyncWorkspaceSessionsFrom(syncCtx, entry.workspace.ID, func(snapshotCtx context.Context) ([]settings.WorkspaceSessionRecord, error) {
		sessions, err := entry.core.ListSessionIndex(snapshotCtx, true)
		if err != nil {
			return nil, err
		}
		taskSnapshots, err := entry.core.ListSessionTaskSnapshots(snapshotCtx)
		if err != nil {
			return nil, err
		}
		taskBySession = make(map[string]core.SessionTaskSnapshot, len(taskSnapshots))
		for _, snapshot := range taskSnapshots {
			taskBySession[snapshot.SessionID] = snapshot
		}
		records := make([]settings.WorkspaceSessionRecord, 0, len(sessions))
		for _, session := range sessions {
			var updatedMs int64
			if !session.UpdatedAt.IsZero() {
				updatedMs = session.UpdatedAt.UTC().UnixMilli()
			}
			record := settings.WorkspaceSessionRecord{
				SessionID:   session.ID,
				WorkspaceID: entry.workspace.ID,
				Title:       session.Title,
				Archived:    session.Archived,
				CreatedAt:   updatedMs,
				UpdatedAt:   updatedMs,
			}
			if task, found := taskBySession[session.ID]; found {
				record.TaskStatus, record.ExecutionID, record.QueueCount = string(task.Status), task.ExecutionID, task.QueueCount
			}
			records = append(records, record)
		}
		syncedRecords = records
		return records, nil
	})
	if err != nil {
		return nil, err
	}
	saved, err := s.store.ListWorkspaceSessions(entry.workspace.ID, true)
	if err != nil {
		return syncedRecords, nil
	}
	if saved == nil {
		saved = []settings.WorkspaceSessionRecord{}
	}
	for index := range saved {
		if task, found := taskBySession[saved[index].SessionID]; found {
			saved[index].TaskStatus, saved[index].ExecutionID, saved[index].QueueCount = string(task.Status), task.ExecutionID, task.QueueCount
		}
	}
	return saved, nil
}

func (s *webWorkspaces) workspaceView(ws webWorkspace) webWorkspaceView {
	name := filepath.Base(ws.Path)
	if name == "" || name == string(filepath.Separator) {
		name = ws.Path
	}
	view := webWorkspaceView{
		ID:       ws.ID,
		Path:     ws.Path,
		Name:     name,
		Sessions: []settings.WorkspaceSessionRecord{},
	}
	if s.store != nil {
		if rec, found, err := s.store.WorkspaceByID(ws.ID); err == nil && found {
			view.Name = rec.Name
			view.LastSessionID = rec.LastSessionID
			view.CreatedAt = rec.CreatedAt
			view.UpdatedAt = rec.UpdatedAt
			view.LastOpenedAt = rec.LastOpenedAt
		}
		if sessions, err := s.store.ListWorkspaceSessions(ws.ID, true); err == nil && sessions != nil {
			view.Sessions = sessions
		}
	}
	s.mu.Lock()
	if entry := s.entries[ws.ID]; entry != nil {
		view.ConfigStale = entry.stale
		view.ConfigError = entry.reloadError
	}
	s.mu.Unlock()
	return view
}

func (s *webWorkspaces) closeWorkspace(id string) error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	return s.closeWorkspaceLocked(id, true)
}

func (s *webWorkspaces) closeWorkspaceLocked(id string, persistClose bool) error {
	s.mu.Lock()
	entry := s.entries[id]
	if entry == nil {
		_, recoverable := s.recoveries[id]
		s.mu.Unlock()
		if (recoverable || s.accounts != nil) && persistClose && s.store != nil {
			if err := s.store.CloseWorkspace(id); err != nil {
				return err
			}
			s.mu.Lock()
			delete(s.recoveries, id)
			if s.initial == id {
				s.initial = ""
			}
			s.mu.Unlock()
			return nil
		}
		return errors.New("workspace not found")
	}
	s.mu.Unlock()
	if entry.attached > 0 || entry.mcp != nil && entry.mcp.Commands.HasJobs() {
		return errWebWorkspaceBusy
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if busy, err := workspaceHasPendingWork(entry.core); err != nil {
		return err
	} else if busy {
		return errWebWorkspaceBusy
	}
	s.mu.Lock()
	if s.entries[id] != entry || entry.closing || s.closing {
		s.mu.Unlock()
		return errors.New("workspace is already closing")
	}
	entry.closing = true
	s.mu.Unlock()
	if s.store != nil {
		if _, err := s.syncEntrySessions(ctx, entry); err != nil {
			s.mu.Lock()
			entry.closing = false
			s.mu.Unlock()
			return err
		}
	}
	if err := entry.core.Close(ctx); err != nil {
		s.mu.Lock()
		entry.closing = false
		s.mu.Unlock()
		if strings.Contains(err.Error(), "cannot close core while a task is running") || strings.Contains(err.Error(), "runtime configuration changes are active") {
			return errWebWorkspaceBusy
		}
		return err
	}
	if persistClose {
		s.closeWorkspaceTerminals(id)
	}

	s.mu.Lock()
	if s.entries[id] == entry {
		delete(s.entries, id)
		filtered := make([]string, 0, len(s.order))
		for _, existing := range s.order {
			if existing != id {
				filtered = append(filtered, existing)
			}
		}
		s.order = filtered
		if s.initial == id {
			if len(s.order) > 0 {
				s.initial = s.order[0]
			} else {
				s.initial = ""
			}
		}
	}
	s.mu.Unlock()
	if persistClose && s.store != nil {
		_ = s.store.CloseWorkspace(id)
	}
	if opened := s.listOpened(); len(opened) > 0 {
		s.mu.Lock()
		if s.initial == "" || s.entries[s.initial] == nil {
			s.initial = opened[0].ID
		}
		s.mu.Unlock()
	}
	return entry.host.Shutdown(ctx)
}

func (s *webWorkspaces) reloadAffected(scope string) ([]webWorkspace, bool, bool, []string, error) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	return s.reloadAffectedLocked(scope)
}

func (s *webWorkspaces) reloadAffectedLocked(scope string) ([]webWorkspace, bool, bool, []string, error) {
	canonicalScope := strings.TrimSpace(scope)
	if canonicalScope != "" {
		if resolved, err := filepath.EvalSymlinks(canonicalScope); err == nil {
			canonicalScope = resolved
		}
		canonicalScope = filepath.Clean(canonicalScope)
	}

	s.mu.Lock()
	var targets []*webWorkspaceEntry
	originalOrder := append([]string(nil), s.order...)
	originalInitial := s.initial
	for _, id := range s.order {
		entry := s.entries[id]
		if entry == nil {
			continue
		}
		if canonicalScope == "" || entry.workspace.Path == canonicalScope {
			targets = append(targets, entry)
		}
	}
	pendingPath := s.pendingInitial
	s.mu.Unlock()
	restoreWorkspaceOrder := func() {
		s.mu.Lock()
		seen := make(map[string]bool, len(s.entries))
		ordered := make([]string, 0, len(s.entries))
		for _, id := range originalOrder {
			if s.entries[id] != nil && !seen[id] {
				ordered = append(ordered, id)
				seen[id] = true
			}
		}
		for _, id := range s.order {
			if s.entries[id] != nil && !seen[id] {
				ordered = append(ordered, id)
				seen[id] = true
			}
		}
		s.order = ordered
		if s.entries[originalInitial] != nil {
			s.initial = originalInitial
		} else if s.entries[s.initial] == nil {
			s.initial = ""
			if len(ordered) > 0 {
				s.initial = ordered[0]
			}
		}
		s.mu.Unlock()
	}

	pending := false
	var failures []error
	var mcpWarnings []string
	reloadedTargets := 0
	hotReloadedTargets := 0
	for _, entry := range targets {
		hotReloaded, configPending, entryWarnings, err := s.reloadConfigEntryLocked(entry)
		if len(entryWarnings) > 0 {
			mcpWarnings = append(mcpWarnings, entryWarnings...)
		}
		switch {
		case errors.Is(err, errWebWorkspaceBusy) || configPending:
			pending = true
			if hotReloaded {
				hotReloadedTargets++
			}
			s.deferReload(entry.workspace.Path)
		case err != nil:
			failures = append(failures, fmt.Errorf("%s: %w", entry.workspace.Path, err))
		default:
			reloadedTargets++
			if hotReloaded {
				hotReloadedTargets++
			}
		}
	}
	restoreWorkspaceOrder()
	reloaded := reloadedTargets == len(targets)
	hotReloaded := len(targets) > 0 && hotReloadedTargets == len(targets) && len(failures) == 0
	if len(targets) == 0 {
		s.mu.Lock()
		hasOpened := len(s.entries) != 0
		s.mu.Unlock()
		if !hasOpened && pendingPath != "" {
			if _, newEntry, err := s.openLocked(pendingPath, true); err != nil {
				if !errors.Is(err, errWebConfigRequired) {
					failures = append(failures, fmt.Errorf("%s: %w", pendingPath, err))
				}
				reloaded = false
			} else {
				if newEntry != nil && s.store != nil {
					_, _ = s.syncEntrySessions(context.Background(), newEntry)
				}
				reloaded = true
			}
		} else {
			reloaded = true
			hotReloaded = true
		}
	}
	if pending || len(failures) > 0 {
		return s.listOpened(), reloaded, hotReloaded, mcpWarnings, &webWorkspaceReloadError{pending: pending, failures: failures}
	}
	return s.listOpened(), reloaded, hotReloaded, mcpWarnings, nil
}

// reloadConfigEntryLocked applies updated configuration in-place when the
// workspace Core supports it, skipping unchanged workspaces and preserving
// active WebSockets and terminals. It falls back to full Core rebuild when
// configuration removes required fields or Core is not yet running.
func (s *webWorkspaces) reloadConfigEntryLocked(entry *webWorkspaceEntry) (hotReloaded bool, configPending bool, mcpWarnings []string, err error) {
	if entry == nil {
		return false, false, nil, errors.New("workspace not found")
	}
	nextProject, configured, cfgErr := s.projectFor(entry.workspace.Path)
	if cfgErr != nil || !configured || entry.core == nil {
		return false, false, nil, s.reloadWorkspaceEntryLocked(entry)
	}
	s.mu.Lock()
	prevProject := entry.project
	prevStale := entry.stale
	prevConfigPending := entry.configPending
	s.mu.Unlock()
	if !prevStale && !prevConfigPending && reflect.DeepEqual(prevProject, nextProject) {
		s.mu.Lock()
		entry.reloadError = ""
		s.mu.Unlock()
		return true, false, nil, nil
	}
	if prevConfigPending {
		if busy, busyErr := workspaceHasPendingWork(entry.core); busyErr == nil && busy {
			return false, true, nil, nil
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var res bootstrap.ReloadResult
	var reloadErr error
	instructions := hostPersonalInstructions(projectMCPServers(nextProject), true)
	if entry.mcp != nil {
		res, reloadErr = entry.mcp.ReloadProjectConfig(ctx, nextProject, instructions)
	} else {
		coreRes, err := entry.core.ReloadProjectConfig(ctx, nextProject, instructions)
		res = bootstrap.ReloadResult{Reloaded: coreRes.Reloaded}
		reloadErr = err
	}
	if reloadErr != nil {
		s.mu.Lock()
		entry.stale = true
		entry.configPending = false
		entry.reloadError = reloadErr.Error()
		s.mu.Unlock()
		return false, false, nil, reloadErr
	}
	pendingUpdate := res.MCPPending || res.SubagentPending || res.ToolsPending
	s.mu.Lock()
	if res.Reloaded {
		entry.project = nextProject
	}
	entry.configPending = pendingUpdate
	entry.stale = pendingUpdate
	entry.reloadError = strings.Join(res.MCPWarnings, "; ")
	s.mu.Unlock()
	return res.Reloaded, pendingUpdate, res.MCPWarnings, nil
}

type webWorkspaceReloadError struct {
	pending  bool
	failures []error
}

func (e *webWorkspaceReloadError) Error() string {
	messages := make([]string, 0, len(e.failures)+1)
	if e.pending {
		messages = append(messages, "some workspaces are waiting for active work to finish")
	}
	for _, err := range e.failures {
		messages = append(messages, err.Error())
	}
	return strings.Join(messages, "; ")
}

func (e *webWorkspaceReloadError) Unwrap() []error {
	errs := append([]error(nil), e.failures...)
	if e.pending {
		errs = append(errs, errWebWorkspaceBusy)
	}
	return errs
}

func (e *webWorkspaceReloadError) hasFailures() bool {
	return len(e.failures) > 0
}

func (s *webWorkspaces) reloadWorkspaceEntryLocked(entry *webWorkspaceEntry) error {
	if entry == nil {
		return errors.New("workspace not found")
	}
	markStale := func(reloadErr error) {
		s.mu.Lock()
		entry.stale = true
		entry.configPending = false
		entry.reloadError = ""
		if reloadErr != nil {
			entry.reloadError = reloadErr.Error()
		}
		s.mu.Unlock()
	}
	busy, err := workspaceHasPendingWork(entry.core)
	if err != nil {
		markStale(err)
		return err
	}
	if busy {
		markStale(nil)
		return errWebWorkspaceBusy
	}
	var previous core.ProjectConfig
	encoded, err := json.Marshal(entry.project)
	if err != nil {
		markStale(err)
		return err
	}
	if err := json.Unmarshal(encoded, &previous); err != nil {
		markStale(err)
		return err
	}
	restorePrevious := func(cause error) error {
		_, restored, restoreErr := s.openLockedWithProject(entry.workspace.Path, false, &previous)
		if restoreErr != nil {
			combined := fmt.Errorf("workspace reload failed (%v); previous configuration restore failed (%w)", cause, restoreErr)
			s.recordRecovery(entry.workspace.ID, entry.workspace.Path, combined)
			return combined
		}
		s.mu.Lock()
		restored.stale = true
		restored.reloadError = cause.Error()
		s.mu.Unlock()
		if s.store != nil {
			_, _ = s.syncEntrySessions(context.Background(), restored)
		}
		return fmt.Errorf("workspace reload failed; previous configuration restored: %w", cause)
	}
	if err := s.closeWorkspaceLocked(entry.workspace.ID, false); err != nil {
		s.mu.Lock()
		stillOpen := s.entries[entry.workspace.ID] == entry
		s.mu.Unlock()
		if stillOpen {
			if errors.Is(err, errWebWorkspaceBusy) {
				markStale(nil)
			} else {
				markStale(err)
			}
			return err
		}
		return restorePrevious(err)
	}
	_, reopened, reloadErr := s.openLocked(entry.workspace.Path, false)
	if reloadErr == nil {
		s.mu.Lock()
		reopened.stale = false
		reopened.reloadError = ""
		s.mu.Unlock()
		if s.store != nil {
			_, _ = s.syncEntrySessions(context.Background(), reopened)
		}
		return nil
	}
	return restorePrevious(reloadErr)
}

func (s *webWorkspaces) configSavedResult(scope string) (map[string]any, error) {
	opened := s.listOpened()
	s.mu.Lock()
	pendingPath := s.pendingInitial
	initial := s.initial
	needsSetup := s.needsSetup
	s.mu.Unlock()
	reloaded := false
	hotReloaded := false
	reloadPending := false
	var reloadErr error
	var reconnectError string
	var mcpWarnings []string
	if (len(opened) == 0 && pendingPath != "") || len(opened) > 0 {
		var err error
		opened, reloaded, hotReloaded, mcpWarnings, err = s.reloadAffected(scope)
		if err != nil {
			reloadErr = err
			reconnectError = err.Error()
			reloadPending = errors.Is(err, errWebWorkspaceBusy)
			if !hotReloaded {
				reloaded = false
			}
			opened = s.listOpened()
		}
	}
	s.mu.Lock()
	initial = s.initial
	needsSetup = s.needsSetup
	s.mu.Unlock()
	requiresReconnect := !reloaded && !reloadPending
	var workspaceReloadErr *webWorkspaceReloadError
	if errors.As(reloadErr, &workspaceReloadErr) && workspaceReloadErr.hasFailures() {
		requiresReconnect = true
	}
	if reconnectError == "" && len(mcpWarnings) > 0 {
		reconnectError = strings.Join(mcpWarnings, "; ")
	}
	result := map[string]any{
		"ok": true, "reloaded": reloaded, "hotReloaded": hotReloaded, "reloadPending": reloadPending, "requiresReconnect": requiresReconnect,
		"initial": initial, "needsSetup": needsSetup, "workspaces": opened,
	}
	if reconnectError != "" {
		result["reconnectError"] = reconnectError
	}
	if len(mcpWarnings) > 0 {
		result["mcpWarnings"] = mcpWarnings
	}
	return result, nil
}

func (s *webWorkspaces) listOpened() []webWorkspace {
	s.mu.Lock()
	entriesCopy := make(map[string]*webWorkspaceEntry, len(s.entries))
	for id, entry := range s.entries {
		entriesCopy[id] = entry
	}
	orderCopy := append([]string(nil), s.order...)
	store := s.store
	s.mu.Unlock()

	items := make([]webWorkspace, 0, len(entriesCopy))
	seen := make(map[string]struct{}, len(entriesCopy))
	if store != nil {
		if recs, err := store.ListWorkspaces(true); err == nil {
			for _, rec := range recs {
				if entry := entriesCopy[rec.ID]; entry != nil {
					items = append(items, entry.workspace)
					seen[rec.ID] = struct{}{}
				}
			}
		}
	}
	for _, id := range orderCopy {
		if _, ok := seen[id]; ok {
			continue
		}
		if entry := entriesCopy[id]; entry != nil {
			items = append(items, entry.workspace)
		}
	}
	return items
}

func (s *webWorkspaces) defaultRuntimeHandler() http.Handler {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry := s.entries[s.initial]; entry != nil && !entry.closing && entry.host != nil {
		return entry.host
	}
	for _, id := range s.order {
		if entry := s.entries[id]; entry != nil && !entry.closing && entry.host != nil {
			s.initial = id
			return entry.host
		}
	}
	return nil
}

func (s *webWorkspaces) listOpenedDetailed(ctx context.Context) []webWorkspaceView {
	opened := s.listOpened()
	s.mu.Lock()
	entries := make(map[string]*webWorkspaceEntry, len(s.entries))
	recoveries := make(map[string]webWorkspaceRecovery, len(s.recoveries))
	type configStatus struct {
		stale bool
		err   string
	}
	configStatuses := make(map[string]configStatus, len(s.entries))
	for id, entry := range s.entries {
		entries[id] = entry
		configStatuses[id] = configStatus{stale: entry.stale, err: entry.reloadError}
	}
	for id, recovery := range s.recoveries {
		recoveries[id] = recovery
	}
	s.mu.Unlock()
	var records []settings.WorkspaceRecord
	if s.store != nil {
		if recs, err := s.store.ListWorkspacesWithSessions(true); err == nil {
			records = recs
		}
	}
	byID := make(map[string]settings.WorkspaceRecord, len(records))
	for _, rec := range records {
		byID[rec.ID] = rec
	}
	views := make([]webWorkspaceView, 0, len(opened)+len(recoveries))
	for _, ws := range opened {
		if rec, ok := byID[ws.ID]; ok {
			sessions := rec.Sessions
			if sessions == nil {
				sessions = []settings.WorkspaceSessionRecord{}
			}
			view := webWorkspaceView{
				ID:            ws.ID,
				Path:          ws.Path,
				Name:          rec.Name,
				LastSessionID: rec.LastSessionID,
				CreatedAt:     rec.CreatedAt,
				UpdatedAt:     rec.UpdatedAt,
				LastOpenedAt:  rec.LastOpenedAt,
				Sessions:      sessions,
			}
			if status, ok := configStatuses[ws.ID]; ok {
				view.ConfigStale = status.stale
				view.ConfigError = status.err
			}
			views = append(views, view)
			continue
		}
		views = append(views, s.workspaceView(ws))
	}
	for _, rec := range records {
		if entries[rec.ID] != nil {
			continue
		}
		recovery, ok := recoveries[rec.ID]
		if !ok {
			continue
		}
		path := recovery.path
		if path == "" {
			path = rec.Path
		}
		sessions := rec.Sessions
		if sessions == nil {
			sessions = []settings.WorkspaceSessionRecord{}
		}
		views = append(views, webWorkspaceView{
			ID: rec.ID, Path: path, Name: rec.Name, LastSessionID: rec.LastSessionID,
			CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt, LastOpenedAt: rec.LastOpenedAt,
			Sessions: sessions, ConfigError: recovery.error, RecoveryRequired: true,
		})
	}
	if len(views) == 0 {
		return []webWorkspaceView{}
	}
	type taskSnapshotResult struct {
		workspaceID string
		snapshots   []core.SessionTaskSnapshot
	}
	taskCtx, cancelTasks := context.WithTimeout(ctx, 5*time.Second)
	results := make(chan taskSnapshotResult, len(views))
	var taskWG sync.WaitGroup
	for _, view := range views {
		entry := entries[view.ID]
		if entry == nil || entry.core == nil {
			continue
		}
		taskWG.Add(1)
		go func(workspaceID string, client *core.Core) {
			defer taskWG.Done()
			snapshots, err := client.ListSessionTaskSnapshots(taskCtx)
			if err == nil {
				results <- taskSnapshotResult{workspaceID: workspaceID, snapshots: snapshots}
			}
		}(view.ID, entry.core)
	}
	taskWG.Wait()
	cancelTasks()
	close(results)
	tasksByWorkspace := make(map[string]map[string]core.SessionTaskSnapshot, len(views))
	for result := range results {
		bySession := make(map[string]core.SessionTaskSnapshot, len(result.snapshots))
		for _, snapshot := range result.snapshots {
			bySession[snapshot.SessionID] = snapshot
		}
		tasksByWorkspace[result.workspaceID] = bySession
	}
	for index := range views {
		bySession, hasSnapshot := tasksByWorkspace[views[index].ID]
		if !hasSnapshot {
			continue
		}
		for sessionIndex := range views[index].Sessions {
			if snapshot, found := bySession[views[index].Sessions[sessionIndex].SessionID]; found {
				views[index].Sessions[sessionIndex].TaskStatus = string(snapshot.Status)
				views[index].Sessions[sessionIndex].ExecutionID = snapshot.ExecutionID
				views[index].Sessions[sessionIndex].QueueCount = snapshot.QueueCount
			} else {
				views[index].Sessions[sessionIndex].TaskStatus = string(core.TaskIdle)
				views[index].Sessions[sessionIndex].ExecutionID = ""
				views[index].Sessions[sessionIndex].QueueCount = 0
			}
		}
	}
	return views
}

func (s *webWorkspaces) reloadWorkspace(id string) error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.mu.Lock()
	entry := s.entries[id]
	s.mu.Unlock()
	if entry == nil {
		if s.store == nil {
			return errors.New("workspace not found")
		}
		record, found, err := s.store.WorkspaceByID(id)
		if err != nil {
			return err
		}
		if !found {
			return errors.New("workspace not found")
		}
		_, entry, err = s.openLocked(record.Path, true)
		if err != nil {
			s.recordRecovery(record.ID, record.Path, err)
			return err
		}
		s.clearRecovery(record.ID)
		if s.store != nil {
			_, _ = s.syncEntrySessions(context.Background(), entry)
		}
		return nil
	}
	err := s.reloadWorkspaceEntryLocked(entry)
	if errors.Is(err, errWebWorkspaceBusy) {
		s.deferReload(entry.workspace.Path)
	}
	return err
}

func (s *webWorkspaces) serve(w http.ResponseWriter, r *http.Request) {
	if rest, ok := strings.CutPrefix(r.URL.Path, "/v1/workspaces/"); ok {
		id, tail, _ := strings.Cut(rest, "/")
		s.mu.Lock()
		entry := s.entries[id]
		s.mu.Unlock()
		if entry == nil || (tail != "runtime" && tail != "terminal") {
			http.NotFound(w, r)
			return
		}
		if tail == "terminal" {
			s.serveTerminal(w, r, entry.workspace.ID)
			return
		}
		request := r.Clone(r.Context())
		request.URL.Path = "/v1/runtime"
		request.URL.RawPath = ""
		entry.host.ServeHTTP(w, request)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "use POST", http.StatusMethodNotAllowed)
		return
	}
	var input struct {
		ID             string                  `json:"id"`
		SessionID      string                  `json:"sessionId"`
		Path           string                  `json:"path"`
		Language       string                  `json:"language"`
		Theme          string                  `json:"theme"`
		Scope          string                  `json:"scope"`
		Document       map[string]any          `json:"document"`
		ImportID       string                  `json:"importId"`
		Text           string                  `json:"text"`
		Mode           string                  `json:"mode"`
		Address        string                  `json:"address"`
		Name           string                  `json:"name"`
		Token          *string                 `json:"token"`
		RememberToken  bool                    `json:"rememberToken"`
		Provider       string                  `json:"provider"`
		Protocol       string                  `json:"protocol"`
		BaseURL        string                  `json:"baseURL"`
		APIKey         *string                 `json:"apiKey"`
		APIKeyEnv      string                  `json:"apiKeyEnv"`
		PermissionMode string                  `json:"permissionMode"`
		Preferences    *settings.UIPreferences `json:"preferences"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	var result any
	var err error
	switch r.URL.Path {
	case "/_lune/workspaces":
		language, theme := "", ""
		var recent []settings.RecentWorkspace
		if s.store != nil {
			language, _ = s.store.WebLanguage()
			theme, _ = s.store.WebTheme()
			recent, _ = s.store.RecentWorkspaces()
		}
		opened := s.listOpenedDetailed(r.Context())
		s.mu.Lock()
		initial := s.initial
		needsSetup := s.needsSetup
		defaultPath := s.pendingInitial
		s.mu.Unlock()
		if len(opened) > 0 {
			initial = opened[0].ID
			s.mu.Lock()
			s.initial = initial
			s.mu.Unlock()
			if defaultPath == "" {
				defaultPath = opened[0].Path
			}
		}
		if defaultPath == "" {
			defaultPath, _ = os.UserHomeDir()
		}
		result = map[string]any{
			"initial":     initial,
			"items":       opened,
			"recent":      recent,
			"needsSetup":  needsSetup,
			"defaultPath": defaultPath,
			"language":    language,
			"theme":       theme,
			"preferences": settings.DefaultUIPreferences(),
		}
		if s.store != nil {
			if preferences, prefsErr := s.store.WebUIPreferences(); prefsErr == nil {
				result.(map[string]any)["preferences"] = preferences
			}
		}
	case "/_lune/language":
		if s.store != nil {
			err = s.store.SaveWebLanguage(input.Language)
		}
		result = map[string]string{"language": input.Language}
	case "/_lune/preferences":
		if s.store != nil {
			if input.Preferences != nil {
				err = s.store.SaveWebUIPreferences(*input.Preferences)
			} else if input.Language != "" {
				err = s.store.SaveWebLanguage(input.Language)
			}
			if err == nil && input.Theme != "" {
				err = s.store.SaveWebTheme(input.Theme)
			}
		}
		preferences := settings.DefaultUIPreferences()
		if s.store != nil && err == nil {
			preferences, err = s.store.WebUIPreferences()
		}
		result = map[string]any{"ok": err == nil, "preferences": preferences}
	case "/_lune/open-workspace":
		var ws webWorkspace
		ws, err = s.open(input.Path)
		if err == nil {
			result = s.workspaceView(ws)
		}
	case "/_lune/close-workspace":
		err = s.closeWorkspace(input.ID)
		result = map[string]any{"ok": err == nil}
	case "/_lune/workspaces/select":
		s.mu.Lock()
		entry := s.entries[input.ID]
		_, recoverable := s.recoveries[input.ID]
		if entry != nil || recoverable {
			s.initial = input.ID
		}
		s.mu.Unlock()
		if entry == nil && !recoverable {
			err = errors.New("workspace not found")
		} else if s.store != nil {
			err = s.store.SelectWorkspace(input.ID)
		}
		result = map[string]any{"ok": err == nil}
	case "/_lune/workspaces/active-session":
		if input.ID == "" && input.Path != "" && s.store != nil {
			rec, _, lookupErr := s.store.WorkspaceByPath(input.Path)
			if lookupErr != nil {
				err = lookupErr
				break
			}
			input.ID = rec.ID
		}
		s.mu.Lock()
		entry := s.entries[input.ID]
		s.mu.Unlock()
		if entry == nil {
			err = errors.New("workspace not found")
		} else if strings.TrimSpace(input.SessionID) == "" {
			err = errors.New("sessionId is required")
		} else if s.store != nil {
			_, _ = s.syncEntrySessions(r.Context(), entry)
			err = s.store.RememberWorkspaceActiveSession(input.ID, input.SessionID)
		}
		result = map[string]any{"ok": err == nil}
	case "/_lune/workspaces/sessions/sync":
		s.mu.Lock()
		entry := s.entries[input.ID]
		s.mu.Unlock()
		if entry == nil {
			err = errors.New("workspace not found")
		} else {
			var sessions []settings.WorkspaceSessionRecord
			sessions, err = s.syncEntrySessions(r.Context(), entry)
			if err == nil {
				result = map[string]any{"ok": true, "sessions": sessions}
			}
		}
	case "/_lune/workspaces/delegation":
		result = map[string]any{"items": s.delegationViews(input.ID)}
	case "/_lune/reload-workspace":
		err = s.reloadWorkspace(input.ID)
		result = map[string]any{"ok": err == nil}
	case "/_lune/browse-directories":
		result, err = s.browse(input.Path)
	case "/_lune/config/get":
		if s.store == nil {
			err = errors.New("settings database is unavailable")
		} else {
			result, err = s.store.WebConfig(input.Scope)
		}
	case "/_lune/config/import":
		if s.store == nil {
			err = errors.New("settings database is unavailable")
		} else {
			result, err = s.store.PrepareWebImport(input.Text)
		}
	case "/_lune/providers/models":
		if s.store == nil {
			err = errors.New("settings database is unavailable")
		} else {
			var models []settings.ProviderModelInfo
			models, err = s.store.FetchWebProviderModels(r.Context(), input.Scope, input.Provider)
			result = map[string]any{"models": models}
		}
	case "/_lune/providers/test":
		if s.store == nil {
			err = errors.New("settings database is unavailable")
		} else {
			started := time.Now()
			var apiKey *string
			if input.APIKey != nil {
				apiKey = input.APIKey
			}
			models, testErr := s.store.TestWebProvider(r.Context(), input.Scope, settings.ProviderTestInput{
				Provider: input.Provider, Protocol: input.Protocol, BaseURL: input.BaseURL, APIKey: apiKey, APIKeyEnv: input.APIKeyEnv,
			})
			if testErr != nil {
				result = map[string]any{"ok": false, "durationMs": time.Since(started).Milliseconds(), "error": "Provider connection failed. Check the URL, credentials, and network."}
			} else {
				result = map[string]any{"ok": true, "durationMs": time.Since(started).Milliseconds(), "modelCount": len(models), "models": models}
			}
		}
	case "/_lune/config/save":
		if s.store == nil {
			err = errors.New("settings database is unavailable")
		} else {
			err = s.store.SaveWebConfig(input.Scope, input.Document, input.ImportID)
			if err == nil {
				result, err = s.configSavedResult(input.Scope)
			}
		}
	case "/_lune/config/reset":
		if s.store == nil {
			err = errors.New("settings database is unavailable")
		} else {
			err = s.store.ResetWebWorkspaceConfig(input.Scope)
			if err == nil {
				result, err = s.configSavedResult(input.Scope)
			}
		}
	case "/_lune/connections/list":
		if s.store == nil {
			err = errors.New("settings database is unavailable")
		} else {
			var items []settings.WebConnection
			items, err = s.store.WebConnections()
			result = map[string]any{"items": items, "notice": ""}
		}
	case "/_lune/connections/save":
		if s.store == nil {
			err = errors.New("settings database is unavailable")
		} else {
			mode := input.Mode
			if mode == "" {
				mode = "remote"
			}
			err = s.store.SaveWebConnection(mode, input.Address, input.Name, input.Token, input.RememberToken)
			result = map[string]any{"ok": err == nil}
		}
	case "/_lune/connections/delete":
		if s.store == nil {
			err = errors.New("settings database is unavailable")
		} else {
			err = s.store.DeleteWebConnection(input.Mode, input.Address)
			result = map[string]any{"ok": err == nil}
		}
	case "/_lune/connections/token":
		if s.store == nil {
			err = errors.New("settings database is unavailable")
		} else {
			var tok string
			tok, err = s.store.WebRemoteToken(input.Address)
			result = map[string]string{"token": tok}
		}
	case "/_lune/workspaces/permission":
		var mode core.PermissionMode
		mode, err = slashcmd.ParsePermissionMode(input.PermissionMode)
		if err == nil {
			targetPath := strings.TrimSpace(input.Path)
			var liveCore *core.Core
			if input.ID != "" {
				s.mu.Lock()
				entry := s.entries[input.ID]
				if entry != nil {
					targetPath = entry.workspace.Path
					liveCore = entry.core
				}
				s.mu.Unlock()
			}
			if liveCore != nil {
				err = liveCore.SetPermissionMode(mode)
			}
			if err == nil && s.store != nil && targetPath != "" {
				err = s.store.SaveWorkspacePermissionMode(targetPath, string(mode))
			}
			if err == nil {
				result = map[string]any{"mode": string(mode)}
			}
		}
	default:
		http.NotFound(w, r)
		return
	}

	if err != nil {
		if errors.Is(err, errWebWorkspaceBusy) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if errors.Is(err, errWebConfigRequired) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusPreconditionFailed)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error(), "needsSetup": true})
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

func (s *webWorkspaces) browse(path string) (any, error) {
	if strings.TrimSpace(path) == "" {
		s.mu.Lock()
		if len(s.order) > 0 && s.entries[s.order[0]] != nil {
			path = s.entries[s.order[0]].workspace.Path
		} else if s.pendingInitial != "" {
			path = s.pendingInitial
		}
		s.mu.Unlock()
		if path == "" {
			path, _ = os.UserHomeDir()
		}
	}
	if !filepath.IsAbs(path) {
		return nil, errors.New("enter an absolute directory path")
	}
	path = filepath.Clean(path)
	folders, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	directories := make([]string, 0, len(folders))
	for _, folder := range folders {
		if folder.IsDir() && !strings.EqualFold(folder.Name(), ".lune") {
			directories = append(directories, filepath.Join(path, folder.Name()))
		}
	}
	sort.Strings(directories)
	parent := filepath.Dir(path)
	if parent == path {
		parent = ""
	}
	recent := []string{}
	seenRecent := map[string]struct{}{}
	if s.store != nil {
		if recs, err := s.store.ListWorkspaces(false); err == nil {
			for _, rec := range recs {
				if _, ok := seenRecent[rec.Path]; !ok {
					seenRecent[rec.Path] = struct{}{}
					recent = append(recent, rec.Path)
				}
			}
		}
		if items, err := s.store.RecentWorkspaces(); err == nil {
			for _, item := range items {
				if _, ok := seenRecent[item.Path]; !ok {
					seenRecent[item.Path] = struct{}{}
					recent = append(recent, item.Path)
				}
			}
		}
	}
	return map[string]any{"path": path, "parent": parent, "directories": directories, "recent": recent}, nil
}

func (s *webWorkspaces) shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closing = true
	entries := make([]*webWorkspaceEntry, 0, len(s.entries))
	for _, entry := range s.entries {
		entries = append(entries, entry)
	}
	s.mu.Unlock()
	s.closeAllTerminals()
	if s.store != nil {
		for _, entry := range entries {
			_, _ = s.syncEntrySessions(ctx, entry)
		}
	}
	results := make(chan error, len(entries)*2)
	for _, entry := range entries {
		go func(e *webWorkspaceEntry) {
			results <- e.host.Shutdown(ctx)
			results <- e.core.Shutdown(ctx)
		}(entry)
	}
	var err error
	for range entries {
		err = errors.Join(err, <-results, <-results)
	}
	return err
}

// webDelegationView reports the delegation limits the running Core actually uses.
type webDelegationView struct {
	WorkspaceID      string `json:"workspaceId"`
	Enabled          bool   `json:"enabled"`
	Parallel         int    `json:"parallel"`
	ChildrenPerAgent int    `json:"childrenPerAgent"`
	Depth            int    `json:"depth"`
	Profiles         int    `json:"profiles"`
	ConfigStale      bool   `json:"configStale"`
}

func (s *webWorkspaces) delegationViews(id string) []webDelegationView {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	s.mu.Lock()
	type snapshot struct {
		id     string
		core   *core.Core
		preset *bootstrap.Runtime
		stale  bool
	}
	var snaps []snapshot
	ids := s.order
	if id != "" {
		ids = []string{id}
	}
	for _, wid := range ids {
		if entry := s.entries[wid]; entry != nil {
			snaps = append(snaps, snapshot{id: wid, core: entry.core, preset: entry.mcp, stale: entry.stale})
		}
	}
	s.mu.Unlock()
	views := make([]webDelegationView, 0, len(snaps))
	for _, snap := range snaps {
		var subagentCfg subagent.Config
		if snap.preset != nil {
			subagentCfg = snap.preset.SubagentConfig()
		}
		depth := subagentCfg.EffectiveDepth()
		views = append(views, webDelegationView{
			WorkspaceID:      snap.id,
			Enabled:          subagentCfg.MaxChildrenPerAgent > 0 && depth > 0,
			Parallel:         snap.core.MaxParallelAgents(),
			ChildrenPerAgent: subagentCfg.MaxChildrenPerAgent,
			Depth:            depth,
			Profiles:         len(snap.core.ListModelProfiles()),
			ConfigStale:      snap.stale,
		})
	}
	return views
}

// deferReload marks matching workspaces stale and reloads them once their
// active, queued, and paused work has finished, so saved limits are applied.
func (s *webWorkspaces) deferReload(scope string) {
	canonicalScope := strings.TrimSpace(scope)
	if canonicalScope != "" {
		if resolved, err := filepath.EvalSymlinks(canonicalScope); err == nil {
			canonicalScope = resolved
		}
		canonicalScope = filepath.Clean(canonicalScope)
	}
	s.mu.Lock()
	for _, id := range s.order {
		if entry := s.entries[id]; entry != nil && (canonicalScope == "" || entry.workspace.Path == canonicalScope) {
			entry.stale = true
			entry.reloadError = ""
		}
	}
	if s.idleReloads == nil {
		s.idleReloads = map[string]bool{}
	}
	if s.idleReloads[canonicalScope] {
		s.mu.Unlock()
		return
	}
	s.idleReloads[canonicalScope] = true
	s.mu.Unlock()
	go func() {
		defer func() {
			s.mu.Lock()
			delete(s.idleReloads, canonicalScope)
			s.mu.Unlock()
		}()
		deadline := time.Now().Add(6 * time.Hour)
		delay := time.Second
		for time.Now().Before(deadline) {
			time.Sleep(delay)
			s.mu.Lock()
			closing := s.closing
			s.mu.Unlock()
			if closing {
				return
			}
			if _, _, _, _, err := s.reloadAffected(canonicalScope); err == nil {
				return
			} else if !errors.Is(err, errWebWorkspaceBusy) {
				return
			}
			if delay < 5*time.Second {
				delay += time.Second
			}
		}
	}()
}

func (w *webWorkspaces) requiresSetup() bool { w.mu.Lock(); defer w.mu.Unlock(); return w.needsSetup }
func (workspaces *webWorkspaces) restore(workspace string, stderr io.Writer) error {
	if records, listErr := workspaces.store.ListWorkspaces(true); listErr == nil {
		for _, rec := range records {
			info, statErr := os.Stat(rec.Path)
			if statErr != nil || !info.IsDir() {
				fmt.Fprintf(stderr, "Skipping unavailable workspace %s\n", rec.Path)
				_ = workspaces.store.CloseWorkspace(rec.ID)
				continue
			}
			if _, openErr := workspaces.openWithOptions(rec.Path, false); errors.Is(openErr, errWebConfigRequired) {
				workspaces.mu.Lock()
				if workspaces.pendingInitial == "" {
					workspaces.pendingInitial = rec.Path
				}
				workspaces.needsSetup = true
				workspaces.mu.Unlock()
				fmt.Fprintln(stderr, "No model provider configured in settings DB yet; open Settings in Web UI to configure providers and models.")
				break
			} else if openErr != nil {
				workspaces.recordRecovery(rec.ID, rec.Path, openErr)
				fmt.Fprintf(stderr, "Failed to restore workspace %s: %v\n", rec.Path, openErr)
			}
		}
	}

	if strings.TrimSpace(workspace) != "" {
		abs, err := filepath.Abs(workspace)
		if err != nil {
			return err
		}
		canonicalArg, canonErr := workspacefs.CanonicalPath(abs)
		if canonErr != nil {
			canonicalArg = filepath.Clean(abs)
		}
		alreadyOpen := false
		for _, item := range workspaces.listOpened() {
			if item.Path == canonicalArg {
				alreadyOpen = true
				break
			}
		}
		if !alreadyOpen && !workspaces.requiresSetup() {
			if _, err := workspaces.openWithOptions(abs, true); errors.Is(err, errWebConfigRequired) {
				workspaces.mu.Lock()
				if workspaces.pendingInitial == "" {
					workspaces.pendingInitial = abs
				}
				workspaces.needsSetup = true
				workspaces.mu.Unlock()
				fmt.Fprintln(stderr, "No model provider configured in settings DB yet; open Settings in Web UI to configure providers and models.")
			} else if err != nil && len(workspaces.listOpened()) == 0 {
				return err
			} else if err != nil {
				fmt.Fprintf(stderr, "Failed to open workspace %s: %v\n", abs, err)
			}
		}
	}
	if opened := workspaces.listOpened(); len(opened) > 0 {
		workspaces.mu.Lock()
		workspaces.initial = opened[0].ID
		workspaces.mu.Unlock()
	}

	return nil
}

// Called under lifecycleMu. A busy session may belong to a short-lived CLI.
// Keep discovery pending so the service retries before declaring itself idle.
func (e *webWorkspaceEntry) restoreWorkers(ctx context.Context) error {
	if e.retryWorkers == nil {
		return nil
	}
	active, err := e.retryWorkers.ActiveCommandSessions(ctx, e.workspace.Path)
	if err != nil {
		return err
	}
	for _, id := range active {
		if attachErr := e.core.RestoreSessionResources(ctx, id); attachErr != nil {
			err = errors.Join(err, attachErr)
		}
	}
	if err == nil {
		e.retryWorkers = nil
	}
	return err
}
