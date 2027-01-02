package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/cachewire"
	"github.com/afterlune/lune/app/internal/modelauth"
	"github.com/afterlune/lune/app/internal/modelruntime"
	"github.com/afterlune/lune/app/internal/settings"
)

// The native helper owns the OAuth account and the provider transport.
// No endpoint, credential, account ID or general-purpose HTTP request
// can be supplied by the Linux runner.
type loginInfo struct {
	Binding        string
	Model          string
	Window, Output int64
	Cache          model.PromptCacheCapabilities
}

type loginRequest struct {
	Request model.ModelRequest
	Purpose modelruntime.UsagePurpose
	Cache   *model.PromptCacheHint
	Timeout time.Duration
	Stream  bool
}

type loginFrame struct {
	Event      *model.ModelStreamEvent `json:",omitempty"`
	Result     *model.ModelResponse    `json:",omitempty"`
	TurnState  string                  `json:",omitempty"`
	Native     *model.ProviderContext  `json:",omitempty"`
	Failure    model.ErrorCategory     `json:",omitempty"`
	HTTPStatus int                     `json:",omitempty"`
	Prefix     cachewire.Prefix        `json:",omitzero"`
}

func serveChatGPT(in io.Reader, out io.Writer) error {
	store, err := settings.OpenUser()
	if err != nil {
		return errors.New("cannot open ChatGPT settings")
	}
	defer store.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	provider, profile, err := modelauth.New(store).SelectedChatGPT(ctx)
	if err != nil {
		return err
	}
	info := loginInfo{Binding: fingerprint(provider.Name()), Model: profile.Model, Window: profile.ContextWindow, Output: profile.MaxOutputTokens}
	if caching, ok := provider.(model.PromptCacheProvider); ok {
		info.Cache = caching.PromptCacheCapabilities(profile)
	}
	return serveLoginProvider(in, out, info, provider, profile)
}

func serveLoginProvider(in io.Reader, out io.Writer, info loginInfo, provider model.Provider, profile model.ModelProfile) error {
	enc := json.NewEncoder(out)
	if err := enc.Encode(info); err != nil {
		return err
	}
	var history cachewire.History
	input := bufio.NewScanner(in)
	input.Buffer(nil, model.MaxStreamBytes)
	for input.Scan() {
		var wire loginRequest
		if json.Unmarshal(input.Bytes(), &wire) != nil || wire.Timeout <= 0 || wire.Timeout > caseTimeout ||
			wire.Request.Model != profile.Model || wire.Request.Input == nil || wire.Request.MaxOutputTokens == nil ||
			*wire.Request.MaxOutputTokens <= 0 || *wire.Request.MaxOutputTokens > caseBudget {
			return errors.New("invalid benchmark model request")
		}
		wire.Request.PromptCache = wire.Cache
		ctx, cancel := context.WithTimeout(context.Background(), wire.Timeout)
		thread := ""
		if wire.Cache != nil {
			thread = wire.Cache.ThreadID
		}
		ctx = modelruntime.WithUsagePurpose(ctx, wire.Purpose)
		ctx, attempt := history.NewTask("", "").WithAttempt(ctx, slog.New(slog.DiscardHandler), "", 1, string(wire.Purpose), thread)
		attempt.SetIdentity("chatgpt", profile.Model, "responses", "")
		var emit func(model.ModelStreamEvent) error
		if wire.Stream {
			emit = func(e model.ModelStreamEvent) error {
				if e.Type == model.ModelStreamFailed || e.Response != nil && (e.Response.Error != nil || e.Response.Status == "incomplete") {
					e = model.ModelStreamEvent{Type: model.ModelStreamFailed}
				}
				e.Raw = nil
				e.Error = nil
				return enc.Encode(loginFrame{Event: &e})
			}
		}
		result, err := provider.StreamResponse(ctx, wire.Request, profile, emit)
		cancel()
		frame := loginFrame{Result: result, Prefix: cachewire.FromContext(ctx)}
		if err != nil || result != nil && (result.Error != nil || result.Status == "incomplete") {
			// A failed response may echo request details. Preserve usage for
			// settlement without forwarding any error body or continuation.
			if result != nil {
				frame.Result = &model.ModelResponse{Status: "failed", Usage: result.Usage}
			}
			frame.Failure = model.ErrorUnknown
			var requestErr *model.RequestError
			if errors.As(err, &requestErr) && requestErr.Category != "" {
				frame.Failure, frame.HTTPStatus = requestErr.Category, requestErr.StatusCode
			}
			if result != nil && result.Status == "incomplete" && result.Error == nil && (err == nil || frame.Failure == model.ErrorProtocol) {
				frame.Failure = model.ErrorProtocol
				frame.Result.Status = "incomplete"
				if result.IncompleteDetails != nil && result.IncompleteDetails.Reason == "max_output_tokens" {
					frame.Result.IncompleteDetails = &model.IncompleteDetails{Reason: "max_output_tokens"}
				}
			}
		} else if result != nil {
			frame.TurnState = result.PromptCacheTurnState
			frame.Native = result.ProviderContext
		}
		if err := enc.Encode(frame); err != nil {
			return err
		}
	}
	return input.Err()
}

// A single serial channel is bound to a single lab host. A broken or
// cancelled exchange is never sent again, even if no reply was received.
type loginProvider struct {
	trace  *trialTrace
	info   loginInfo
	cmd    *exec.Cmd
	input  io.WriteCloser
	output *bufio.Scanner
	mu     sync.Mutex
	broken bool
}

func startLogin(ctx context.Context, helper string) (*loginProvider, error) {
	if !filepath.IsAbs(helper) {
		return nil, errors.New("--oauth-helper must be the absolute path of the native lune-tokenbench executable")
	}
	cmd := exec.CommandContext(ctx, helper, "chatgpt-stdio")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		return nil, err
	}
	p := &loginProvider{cmd: cmd, input: stdin, output: bufio.NewScanner(stdout)}
	p.output.Buffer(nil, model.MaxStreamBytes)
	stop := time.AfterFunc(time.Minute, func() { _ = cmd.Process.Kill() })
	defer stop.Stop()
	if !p.output.Scan() || json.Unmarshal(p.output.Bytes(), &p.info) != nil || p.info.Model == "" || p.info.Binding == "" {
		p.abort()
		_ = p.close()
		return nil, errors.New("ChatGPT helper could not verify the selected account and model")
	}
	return p, nil
}

func (p *loginProvider) abort() { _ = p.cmd.Process.Kill() }
func (p *loginProvider) close() error {
	_ = p.input.Close()
	timer := time.AfterFunc(5*time.Second, p.abort)
	defer timer.Stop()
	if err := p.cmd.Wait(); err != nil && !p.broken {
		return fmt.Errorf("ChatGPT helper exited: %w", err)
	}
	return nil
}
func (p *loginProvider) Name() string { return "chatgpt" }
func (p *loginProvider) PromptCacheCapabilities(model.ModelProfile) model.PromptCacheCapabilities {
	return p.info.Cache
}
func (p *loginProvider) CreateResponse(ctx context.Context, r model.ModelRequest, m model.ModelProfile) (*model.ModelResponse, error) {
	return p.StreamResponse(ctx, r, m, nil)
}
func (p *loginProvider) StreamResponse(ctx context.Context, r model.ModelRequest, m model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.broken || r.Model != p.info.Model || m.Model != p.info.Model {
		return nil, errors.New("ChatGPT benchmark identity unavailable")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	timeout := caseTimeout
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline))
	}
	stop := context.AfterFunc(ctx, p.abort)
	defer stop()
	p.broken = true
	if err := json.NewEncoder(p.input).Encode(loginRequest{Request: r, Purpose: modelruntime.UsagePurposeFromContext(ctx), Cache: r.PromptCache, Timeout: timeout, Stream: emit != nil}); err != nil {
		return nil, errors.New("ChatGPT pipe write failed")
	}
	for p.output.Scan() {
		var frame loginFrame
		if err := json.Unmarshal(p.output.Bytes(), &frame); err != nil {
			return nil, errors.New("invalid ChatGPT pipe response")
		}
		if frame.Event != nil {
			if emit != nil {
				if err := emit(*frame.Event); err != nil {
					return nil, err
				}
			}
			continue
		}
		p.trace.recordPrefix(ctx, frame.Prefix)
		if frame.Result != nil {
			frame.Result.ProviderContext = frame.Native
			frame.Result.PromptCacheTurnState = frame.TurnState
		}
		if frame.Failure != "" {
			return frame.Result, &model.RequestError{Category: frame.Failure, StatusCode: frame.HTTPStatus}
		}
		if frame.Result == nil {
			return nil, errors.New("empty ChatGPT response")
		}
		p.broken = false
		return frame.Result, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, errors.New("ChatGPT helper disconnected with unknown request outcome")
}
