package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	workspacefs "github.com/afterlune/lune/app/extensions/workspace"
	"github.com/afterlune/lune/app/internal/detach"
	"github.com/afterlune/lune/app/internal/filelock"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/modelauth"
	"github.com/afterlune/lune/app/internal/settings"
)

func serviceDirectory() (string, error) {
	root, err := workspacefs.UserDataDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, "local")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	return dir, privateDirectory(dir)
}

type localService struct {
	spaces   *webWorkspaces
	mu       sync.Mutex
	clients  int
	last     time.Time
	draining bool
	terminal sync.Mutex
}

// ServeLocal runs the private per-user service shared by the CLI and desktop binaries.
func ServeLocal() error {
	dir, err := serviceDirectory()
	if err != nil {
		return err
	}
	lock, err := filelock.AcquireFileLock(filepath.Join(dir, "owner.lock"))
	if errors.Is(err, filelock.ErrFileLockInUse) {
		return nil
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	store, err := settings.OpenUser()
	if err != nil {
		return err
	}
	defer store.Close()
	token := rand.Text()
	spaces := &webWorkspaces{token: token, store: store, sharedState: true, diagnostics: io.Discard, accounts: modelauth.New(store)}
	key := filepath.Join(dir, "access")
	if err := os.Remove(key); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.WriteFile(key, []byte(token), 0600); err != nil {
		return err
	}
	defer os.Remove(key)
	listener, err := listenLocal(dir)
	if err != nil {
		return err
	}
	defer listener.Close()
	return (&localService{spaces: spaces}).serve(listener, time.Minute)
}

func (s *localService) serve(listener net.Listener, idle time.Duration) error {
	s.last = time.Now()
	server := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: idle}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	tick := time.NewTicker(min(time.Second, idle))
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			return err
		case now := <-tick.C:
			if !s.tryDrain(now, idle) {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			return errors.Join(server.Shutdown(ctx), s.spaces.shutdown(ctx))
		}
	}
}

func (s *localService) tryDrain(now time.Time, idle time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clients != 0 || now.Sub(s.last) < idle {
		return false
	}
	w := s.spaces
	w.lifecycleMu.Lock()
	defer w.lifecycleMu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.activeTerminals) > 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, e := range w.entries {
		if e.mcp != nil && e.mcp.Commands.HasJobs() {
			return false
		}
		rows, err := e.core.ListSessionTaskSnapshots(ctx)
		if err != nil || len(e.core.ActiveTasks()) != 0 {
			return false
		}
		for _, row := range rows {
			if row.Status == core.TaskRunning || row.Status == core.TaskQueued || row.Status != core.TaskPaused && row.QueueCount > 0 {
				return false
			}
		}
	}
	s.draining = true
	return true
}

func (s *localService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.spaces.token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.spaces.token)) != 1 {
		http.Error(w, "local authentication required", 401)
		return
	}
	s.mu.Lock()
	if s.draining {
		s.mu.Unlock()
		http.Error(w, "local service is stopping", 503)
		return
	}
	s.clients++
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.clients--; s.last = time.Now(); s.mu.Unlock() }()
	switch r.URL.Path {
	case "/local/index":
		spaces := s.spaces
		spaces.lifecycleMu.Lock()
		defer spaces.lifecycleMu.Unlock()
		for _, e := range spaces.entries {
			if _, err := spaces.syncEntrySessions(r.Context(), e); err != nil {
				http.Error(w, "workspace index unavailable", 500)
				return
			}
		}
		records, err := spaces.store.ListWorkspacesWithSessions(true)
		if err != nil {
			http.Error(w, "workspace index unavailable", 500)
			return
		}
		if records == nil {
			records = []settings.WorkspaceRecord{}
		}
		_ = json.NewEncoder(w).Encode(records)
	case "/local/web":
		var opts localSession
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&opts) != nil {
			http.Error(w, "invalid workspace", 400)
			return
		}
		if err := s.spaces.restore(opts.Workspace, io.Discard); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		w.WriteHeader(200)
		if http.NewResponseController(w).Flush() == nil {
			<-r.Context().Done()
		}
	case "/local/stdio", "/local/tui":
		var opts localSession
		if r.Method != "POST" || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&opts) != nil {
			http.Error(w, "invalid session parameters", 400)
			return
		}
		if r.URL.Path == "/local/tui" {
			if !s.terminal.TryLock() {
				http.Error(w, "another terminal is attached", 409)
				return
			}
			defer s.terminal.Unlock()
		}
		s.spaces.lifecycleMu.Lock()
		_, entry, err := s.spaces.openLocked(opts.Workspace, true)
		if err == nil {
			entry.attached++
		}
		s.spaces.lifecycleMu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		defer func() { s.spaces.lifecycleMu.Lock(); entry.attached--; s.spaces.lifecycleMu.Unlock() }()
		conn, b, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: lune\r\n\r\n"); err != nil {
			return
		}
		if r.URL.Path == "/local/stdio" {
			_ = entry.host.ServeStdio(r.Context(), struct {
				io.Reader
				io.Closer
			}{b.Reader, conn}, conn)
		} else {
			s.runTerminal(entry, opts, b.Reader, conn)
		}
	case "/v1/runtime":
		runtime := s.spaces.defaultRuntimeHandler()
		if runtime == nil {
			http.NotFound(w, r)
			return
		}
		runtime.ServeHTTP(w, r)
	default:
		s.spaces.serve(w, r)
	}
}

type localTransport struct{ dir string }

func newLocalTransport() (*localTransport, error) {
	dir, err := serviceDirectory()
	if err != nil {
		return nil, err
	}
	return &localTransport{dir: dir}, nil
}

func (t *localTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	// Only retry the dial. A dropped response must not replay an accepted POST.
	c, err := dialLocal(ctx, t.dir)
	if err != nil {
		exe, e := os.Executable()
		if e != nil {
			return nil, e
		}
		cmd := exec.Command(exe, "__local-service")
		cmd.Dir = t.dir
		detach.Configure(cmd)
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		go func() { _ = cmd.Wait() }()
		for err != nil {
			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("local service startup: %w", err)
			case <-time.After(40 * time.Millisecond):
			}
			c, err = dialLocal(ctx, t.dir)
		}
	}
	token, err := os.ReadFile(filepath.Join(t.dir, "access"))
	if err != nil || len(token) == 0 {
		c.Close()
		return nil, errors.New("local service credentials unavailable")
	}
	req := r.Clone(r.Context())
	req.URL.Scheme = "http"
	req.URL.Host = "local"
	req.Header.Set("Authorization", "Bearer "+string(token))
	transport := http.Transport{DisableKeepAlives: true, DialContext: func(context.Context, string, string) (net.Conn, error) { return c, nil }}
	res, err := transport.RoundTrip(req)
	if err != nil {
		_ = c.Close()
	}
	return res, err
}

func localPost(path string, data []byte, upgrade bool) (io.ReadCloser, error) {
	transport, err := newLocalTransport()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest("POST", "http://local/"+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Close = !upgrade
	if upgrade {
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "lune")
	}
	res, err := transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if upgrade && res.StatusCode == 101 {
		if _, ok := res.Body.(io.Writer); !ok {
			res.Body.Close()
			return nil, errors.New("invalid local stream")
		}
		return res.Body, nil
	}
	if !upgrade && res.StatusCode == 200 {
		return res.Body, nil
	}
	defer res.Body.Close()
	message, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
	return nil, fmt.Errorf("local service %d: %s", res.StatusCode, message)
}

// LocalBridge forwards one desktop transport or one settings request. No provider secrets travel in flags.
func LocalBridge(mode, arg string, in io.Reader, out io.Writer) error {
	if mode == "local" {
		raw, _ := json.Marshal(localSession{Workspace: arg})
		stream, err := localPost("local/stdio", raw, true)
		if err != nil {
			return err
		}
		defer stream.Close()
		go func() { _, _ = io.Copy(stream.(io.Writer), in); stream.Close() }()
		_, err = io.Copy(out, stream)
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(in, 2<<20+1))
	if err != nil || len(raw) > 2<<20 {
		return errors.New("invalid local request")
	}
	var path string
	switch arg {
	case "index":
		path = "local/index"
	case "config/get", "config/import", "config/save", "config/reset", "providers/models", "providers/test", "workspaces/active-session", "workspaces/permission", "close-workspace":
		path = "_lune/" + arg
	default:
		return errors.New("unknown local settings request")
	}
	body, err := localPost(path, raw, false)
	if err != nil {
		return err
	}
	defer body.Close()
	_, err = io.Copy(out, body)
	return err
}
