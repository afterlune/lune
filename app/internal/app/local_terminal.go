package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/resume"
	"github.com/afterlune/lune/app/internal/tui"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/term"
)

func (w *webWorkspaces) projectFor(path string) (core.ProjectConfig, bool, error) {
	if w.accounts == nil {
		// An independent server has no access to local accounts or config.json.
		cfg, ready, err := w.store.EffectiveWebConfig(path)
		if err == nil && ready {
			err = cfg.RequireCredentials()
		}
		return cfg.ProjectConfig, ready, err
	}
	base, err := localBase(w.store, path, w.diagnostics, false)
	if err != nil {
		return core.ProjectConfig{}, false, err
	}
	return newTerminalCatalog(w.store, w.accounts, base.ProjectConfig).project(context.Background(), w.diagnostics)
}

type localSession struct {
	Workspace string
	Flags     CLIFlags
	Notice    string
	Size      tea.WindowSizeMsg
	Profile   colorprofile.Profile
}

type terminalFrame struct {
	Clipboard string             `json:"clipboard,omitempty"`
	Data      []byte             `json:"data,omitempty"`
	Resize    *tea.WindowSizeMsg `json:"resize,omitempty"`
	Switch    *resume.Switch     `json:"switch,omitempty"`
	Error     string             `json:"error,omitempty"`
	Done      bool               `json:"done,omitempty"`
}

type terminalStream struct {
	mu      sync.Mutex
	encoder *json.Encoder
}

func (t *terminalStream) send(f terminalFrame) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.encoder.Encode(f)
}
func (t *terminalStream) Write(data []byte) (int, error) {
	if err := t.send(terminalFrame{Data: data}); err != nil {
		return 0, err
	}
	return len(data), nil
}

func terminalSize() tea.WindowSizeMsg {
	w, h, err := term.GetSize(os.Stdout.Fd())
	if err != nil || w <= 0 || h <= 0 {
		w, h = 120, 36
	}
	return tea.WindowSizeMsg{Width: w, Height: h}
}
func attachTerminal(path string, flags CLIFlags, notice string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	opts := localSession{Workspace: abs, Flags: flags, Notice: notice, Size: terminalSize(), Profile: colorprofile.Detect(os.Stdout, os.Environ())}
	raw, err := json.Marshal(opts)
	if err != nil {
		return err
	}
	stream, err := localPost("local/tui", raw, true)
	if err != nil {
		return err
	}
	defer stream.Close()
	state, err := term.MakeRaw(os.Stdin.Fd())
	if err != nil {
		return err
	}
	defer term.Restore(os.Stdin.Fd(), state)
	restoreOutput, err := prepareTerminalOutput(os.Stdout)
	if err != nil {
		return err
	}
	defer restoreOutput()
	defer io.WriteString(os.Stdout, "\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?2004l\x1b[?1049l\x1b[?25h\x1b[0m")
	reader, err := newTerminalReader()
	if err != nil {
		return err
	}
	defer reader.Close()
	input := &terminalStream{encoder: json.NewEncoder(stream.(io.Writer))}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	defer func() { close(stop); reader.Cancel(); stream.Close(); wg.Wait() }()
	wg.Go(func() { _, _ = io.Copy(input, reader); stream.Close() })
	wg.Go(func() {
		prev := opts.Size
		tick := time.NewTicker(150 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				size := terminalSize()
				if size != prev {
					if err := input.send(terminalFrame{Resize: &size}); err != nil {
						return
					}
					prev = size
				}
			}
		}
	})
	decoder := json.NewDecoder(stream)
	for {
		var f terminalFrame
		if err := decoder.Decode(&f); err != nil {
			return err
		}
		if f.Done {
			if f.Switch != nil {
				return f.Switch
			}
			if f.Error != "" {
				return errors.New(f.Error)
			}
			return nil
		}
		if f.Clipboard != "" {
			if _, err := tui.WriteClipboard(os.Stdout, f.Clipboard); err != nil {
				return err
			}
			continue
		}
		// Bubble Tea expects LF to include a carriage return on Unix pipes.
		// Its Windows renderer uses bare LF to move down in the same column.
		if runtime.GOOS != "windows" && bytes.IndexByte(f.Data, '\n') >= 0 {
			f.Data = bytes.ReplaceAll(f.Data, []byte("\n"), []byte("\r\n"))
		}
		if _, err = os.Stdout.Write(f.Data); err != nil {
			return err
		}
	}
}

func (s *localService) runTerminal(entry *webWorkspaceEntry, opts localSession, reader io.Reader, out io.Writer) {
	w := s.spaces
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	input, pipe := io.Pipe()
	defer input.Close()
	sizes := make(chan tea.WindowSizeMsg, 1)
	go func() {
		defer cancel()
		defer pipe.Close()
		scan := bufio.NewScanner(reader)
		scan.Buffer(nil, 1<<20)
		for scan.Scan() {
			var f terminalFrame
			if json.Unmarshal(scan.Bytes(), &f) != nil {
				return
			}
			if f.Resize != nil {
				select {
				case sizes <- *f.Resize:
				case <-ctx.Done():
					return
				}
			} else if _, err := pipe.Write(f.Data); err != nil {
				return
			}
		}
	}()
	output := &terminalStream{encoder: json.NewEncoder(out)}
	flags := opts.Flags
	result := terminalFrame{Done: true}
	defer func() { _ = output.send(result) }()
	if err := checkResumeTarget(ctx, entry.core, flags); err != nil {
		result.Error = err.Error()
		return
	}
	base, err := localBase(w.store, entry.workspace.Path, w.diagnostics, false)
	if err != nil {
		result.Error = err.Error()
		return
	}
	catalog := newTerminalCatalog(w.store, w.accounts, base.ProjectConfig)
	reload := func(context.Context) error {
		w.lifecycleMu.Lock()
		defer w.lifecycleMu.Unlock()
		_, _, _, err := w.reloadConfigEntryLocked(entry)
		return err
	}
	refreshed := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		refreshed <- catalog.refreshWith(ctx, func() error { return reload(ctx) })
	}()
	defer func() { cancel(); <-finished }()
	err = tui.RunWithOptions(entry.core, tui.LaunchOptions{
		CopyToClient:    func(text string) error { return output.send(terminalFrame{Clipboard: text}) },
		TerminalContext: ctx, Size: opts.Size, ColorProfile: opts.Profile, Resizes: sizes,
		MCP: entry.mcp, Commands: entry.mcp, Toolchains: entry.mcp, SpinnerVerbs: userSpinnerVerbs(),
		ModelConnections:      tui.ModelConnections{Manager: w.accounts, Reload: reload, Refreshed: refreshed},
		ModelConnectionNotice: opts.Notice,
		SessionID:             flags.SessionID, ModelProfile: flags.ModelProfile, PermissionMode: flags.PermissionMode, PlanMode: flags.PlanMode,
		Input: input, Output: output,
	})
	if err != nil && !errors.As(err, &result.Switch) {
		result.Error = err.Error()
	}
}
