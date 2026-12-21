// Package sqlite provides a single-file SQLite persistence backend (lune.db)
// exposing storage.SessionStore, storage.GraphStore, and storage.LeaseGuard
// over one shared *sql.DB connection.
package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"

	graphsqlite "github.com/afterlune/lune/adapters/storage/sqlite/graph"
	"github.com/afterlune/lune/adapters/storage/sqlite/session"
	"github.com/afterlune/lune/adapters/storage/sqlite/stateformat"
	"github.com/afterlune/lune/core/ext"
	"github.com/afterlune/lune/core/storage"
	"github.com/afterlune/luneGraph/checkpoint"

	_ "modernc.org/sqlite"
)

// DatabaseFile is the unified SQLite database filename holding session state,
// generic extension documents, durable events, tool invocations, and luneGraph
// checkpoints.
const DatabaseFile = stateformat.DatabaseFile

// Options configures opening a unified SQLite state directory.
type Options struct {
	Exclusive bool
}

// Store owns one shared SQLite file (lune.db) and the state directory lock.
// Pass Store.Session(), Store.Graph(), and Store (as storage.LeaseGuard) into
// core.Config.
type Store struct {
	sessionStore *session.Store
	graphStore   *graphsqlite.Store[json.RawMessage]
	db           *sql.DB
	stateDir     string
	stateLock    *session.FileLock

	mu     sync.Mutex
	closed bool
}

var _ storage.LeaseGuard = (*Store)(nil)
var _ storage.WorkspaceCoordinator = (*Store)(nil)

// Open acquires the state directory lifecycle lock, opens or initializes
// lune.db with one shared *sql.DB (WAL, MaxOpenConns(1), immediate txlock,
// FULL synchronous, foreign keys ON), and prepares both session/document and
// luneGraph checkpoint tables.
func Open(ctx context.Context, stateDir string, opts Options) (*Store, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	absDir, err := filepath.Abs(stateDir)
	if err != nil {
		return nil, fmt.Errorf("resolve state directory: %w", err)
	}
	if err := os.MkdirAll(absDir, 0700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}
	var lock *session.FileLock
	if opts.Exclusive {
		lock, err = stateformat.OpenExclusive(absDir)
	} else {
		lock, err = stateformat.Open(absDir)
	}
	if err != nil {
		return nil, err
	}
	dbPath := filepath.Join(absDir, DatabaseFile)
	db, err := openSharedDB(dbPath)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	sessStore, err := session.OpenWithDB(db)
	if err != nil {
		_ = db.Close()
		_ = lock.Close()
		return nil, err
	}
	graphStore, err := graphsqlite.OpenWithDB[json.RawMessage](ctx, db, checkpoint.JSON[json.RawMessage]{})
	if err != nil {
		_ = db.Close()
		_ = lock.Close()
		return nil, err
	}
	if err := os.Chmod(dbPath, 0600); err != nil {
		_ = graphStore.Close()
		_ = db.Close()
		_ = lock.Close()
		return nil, fmt.Errorf("secure database permissions: %w", err)
	}
	return &Store{
		sessionStore: sessStore,
		graphStore:   graphStore,
		db:           db,
		stateDir:     absDir,
		stateLock:    lock,
	}, nil
}

func openSharedDB(absPath string) (*sql.DB, error) {
	filePath := filepath.ToSlash(absPath)
	if filepath.VolumeName(absPath) != "" {
		filePath = "/" + filePath
	}
	params := url.Values{}
	params.Set("_busy_timeout", "5000")
	params.Set("_journal_mode", "WAL")
	params.Set("_synchronous", "FULL")
	params.Set("_txlock", "immediate")
	params.Set("_foreign_keys", "ON")
	u := url.URL{Scheme: "file", Path: filePath, RawQuery: params.Encode()}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("open unified database: %w", err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

type nonClosingSession struct {
	*session.Store
	coordinator storage.WorkspaceCoordinator
}

func (nonClosingSession) Close() error           { return nil }
func (nonClosingSession) Capabilities() []string { return []string{"durable", "shared"} }
func (s nonClosingSession) AcquireWorkspaceUse(ctx context.Context, workspace string) (storage.WorkspaceUse, error) {
	return s.coordinator.AcquireWorkspaceUse(ctx, workspace)
}
func (s nonClosingSession) TryAcquireWorkspaceRebind(ctx context.Context, workspace string) (storage.WorkspaceUse, error) {
	return s.coordinator.TryAcquireWorkspaceRebind(ctx, workspace)
}

type nonClosingGraph struct {
	*graphsqlite.Store[json.RawMessage]
}

func (nonClosingGraph) Close() error           { return nil }
func (nonClosingGraph) Capabilities() []string { return []string{"durable"} }

// ShutdownHook returns an ext.ShutdownHook that closes this SQLite Store when Core closes.
func (s *Store) ShutdownHook() ext.ShutdownHook {
	return ext.ShutdownHook{
		Name: "storage.sqlite",
		Close: func(context.Context) error {
			return s.Close()
		},
	}
}

// Session returns a storage.SessionStore backed by the shared lune.db.
// Closing the returned handle is a no-op; call Store.Close() to release resources.
func (s *Store) Session() storage.SessionStore {
	return nonClosingSession{Store: s.sessionStore, coordinator: s}
}

// Graph returns a storage.GraphStore backed by the shared lune.db.
// Closing the returned handle is a no-op; call Store.Close() to release resources.
func (s *Store) Graph() storage.GraphStore { return nonClosingGraph{s.graphStore} }

// DB exposes the underlying shared SQLite handle for diagnostics/tests.
func (s *Store) DB() *sql.DB { return s.db }

// StateDir returns the absolute state directory owning lune.db.
func (s *Store) StateDir() string { return s.stateDir }

// Close closes the graph wrapper, the shared *sql.DB, and releases the state
// directory lock.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()

	var graphErr, dbErr, lockErr error
	if s.graphStore != nil {
		graphErr = s.graphStore.Close()
	}
	if s.db != nil {
		dbErr = s.db.Close()
	}
	if s.stateLock != nil {
		lockErr = s.stateLock.Close()
	}
	return errors.Join(graphErr, dbErr, lockErr)
}

type fileLease struct {
	sessionID string
	lock      *session.FileLock
	once      sync.Once
}

func (l *fileLease) SessionID() string     { return l.sessionID }
func (l *fileLease) Epoch() int64          { return 0 }
func (l *fileLease) Lost() <-chan struct{} { return nil }
func (l *fileLease) Release(context.Context) error {
	var err error
	l.once.Do(func() {
		if l.lock != nil {
			err = l.lock.Close()
		}
	})
	return err
}

// AcquireSession acquires an OS file lock for sessionID under stateDir.
func (s *Store) AcquireSession(_ context.Context, sessionID string) (storage.Lease, error) {
	lock, err := session.AcquireSessionLock(s.stateDir, sessionID)
	if err != nil {
		return nil, err
	}
	return &fileLease{sessionID: sessionID, lock: lock}, nil
}

// ReadSessionIndex lists unarchived sessions from a local lune.db without
// initializing or migrating the database.
func ReadSessionIndex(ctx context.Context, path, workspace string) ([]storage.IndexEntry, error) {
	return session.ReadIndex(ctx, path, workspace)
}

// WorkspaceSessionIndexEntry holds session metadata along with its owning workspace.
type WorkspaceSessionIndexEntry = session.WorkspaceIndexEntry

// ReadAllSessionIndex lists unarchived sessions stored in a local lune.db
// across all workspaces without initializing the database.
func ReadAllSessionIndex(ctx context.Context, path string) ([]WorkspaceSessionIndexEntry, error) {
	return session.ReadAllIndex(ctx, path)
}
