package agentgraph

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/tool"
	graph "github.com/afterlune/luneGraph"
	"github.com/afterlune/luneGraph/checkpoint/memory"
)

type scriptedReadStream func(context.Context, model.ModelRequest, func(model.ModelStreamEvent) error) (*model.ModelResponse, error)

func (f scriptedReadStream) StreamResponse(ctx context.Context, req model.ModelRequest, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	return f(ctx, req, emit)
}
func (f scriptedReadStream) CreateResponse(context.Context, model.ModelRequest) (*model.ModelResponse, error) {
	return nil, errors.New("unexpected non-streaming request")
}

func streamRegistry(t testing.TB) *tool.Registry {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("sample"), 0600); err != nil {
		t.Fatal(err)
	}
	reg, err := tool.NewDefaultRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })
	return reg
}

func streamReadCall(id string) model.OutputFunctionCall {
	return model.OutputFunctionCall{CallID: id, Name: "read_file", Arguments: `{"path":"a.txt"}`}
}
func doneRead(i int, c model.OutputFunctionCall) model.ModelStreamEvent {
	return model.ModelStreamEvent{Type: model.ModelStreamToolCompleted, OutputIndex: &i, ToolCall: &c}
}

func TestStreamReadOverlapAndOrder(t *testing.T) {
	reg := streamRegistry(t)
	var calls atomic.Int32
	first, second := make(chan struct{}), make(chan struct{})
	reg.SetToolCallController(func(ctx context.Context, c model.OutputFunctionCall, run tool.ToolCallExecution) (model.InputFunctionCallOutput, error) {
		calls.Add(1)
		if c.CallID == "one" {
			close(first)
			select {
			case <-second:
			case <-ctx.Done():
				return model.InputFunctionCallOutput{}, ctx.Err()
			}
		}
		out, err := run()
		if c.CallID == "two" {
			close(second)
		}
		return out, err
	})
	requests := 0
	streamer := scriptedReadStream(func(ctx context.Context, req model.ModelRequest, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
		requests++
		if requests == 2 {
			var ids []string
			for _, item := range req.Input.Items {
				if out, ok := item.(model.InputFunctionCallOutput); ok {
					ids = append(ids, out.CallID)
				}
			}
			if strings.Join(ids, ",") != "one,two" {
				return nil, fmt.Errorf("tool outputs %v", ids)
			}
			return teamTextResponse("done"), nil
		}
		a, b := streamReadCall("one"), streamReadCall("two")
		if err := emit(model.ModelStreamEvent{Type: model.ModelStreamToolDelta, Delta: a.Arguments}); err != nil {
			return nil, err
		}
		if calls.Load() != 0 {
			return nil, errors.New("delta executed")
		}
		for i, c := range []model.OutputFunctionCall{a, b} {
			for range 2 {
				if err := emit(doneRead(i, c)); err != nil {
					return nil, err
				}
			}
			select {
			case <-[]chan struct{}{first, second}[i]:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{a, b}}, nil
	})
	a, err := New(streamer, reg)
	if err != nil {
		t.Fatal(err)
	}
	store, _ := memory.New[State](graph.JSONClone[State])
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, result, err := a.Start(ctx, "overlap", nil, model.NewResponseInputText("read"), TaskOptions{}, store, graph.Options{})
	if err != nil || result.Status != graph.StatusCompleted || requests != 2 || calls.Load() != 2 {
		t.Fatalf("status=%s err=%v requests=%d calls=%d", result.Status, err, requests, calls.Load())
	}
}

func TestStreamReadBarriers(t *testing.T) {
	for _, test := range []struct {
		name    string
		barrier model.OutputFunctionCall
	}{
		{"write", model.OutputFunctionCall{Name: "write_file", Arguments: `{"path":"b","content":"x"}`}},
		{"command", model.OutputFunctionCall{Name: "command", Arguments: `{"command":"echo test"}`}},
		{"external", model.OutputFunctionCall{Name: "read_file", Arguments: `{"path":"../outside.txt"}`}},
		{"incomplete", model.OutputFunctionCall{Name: "read_file", Arguments: `{"path":`}},
		{"instruction", streamReadCall("middle")},
		{"invalid", model.OutputFunctionCall{Name: "read_file", Arguments: `{"path":"a.txt","limit":0}`}},
	} {
		t.Run(test.name, func(t *testing.T) {
			reg := streamRegistry(t)
			var n atomic.Int32
			reg.SetToolCallController(func(ctx context.Context, c model.OutputFunctionCall, run tool.ToolCallExecution) (model.InputFunctionCallOutput, error) {
				n.Add(1)
				return run()
			})
			test.barrier.CallID = "middle"
			stream := scriptedReadStream(func(_ context.Context, _ model.ModelRequest, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
				resp := &model.ModelResponse{Status: "completed"}
				for i, c := range []model.OutputFunctionCall{streamReadCall("one"), test.barrier, streamReadCall("three")} {
					if err := emit(doneRead(i, c)); err != nil {
						return nil, err
					}
					resp.Output = append(resp.Output, c)
				}
				return resp, nil
			})
			a, _ := NewWithOptions(stream, reg, AgentOptions{ProjectInstructionsForTool: func(_ context.Context, _ State, c model.OutputFunctionCall) ([]ProjectInstruction, error) {
				if c.CallID == "middle" && test.name == "instruction" {
					return []ProjectInstruction{{Path: "src/AGENTS.md", Content: "stop"}}, nil
				}
				return []ProjectInstruction{{Path: "missing/AGENTS.md"}}, nil
			}})
			reader := readStream{agent: a, stream: stream, state: State{RunID: "run", RoundInvocationIDs: true, VisibleTools: []string{"read_file", "write_file", "command"}}}
			_, err := reader.StreamResponse(t.Context(), model.ModelRequest{}, nil)
			if err != nil || len(reader.outputs) != 1 || reader.outputs[0].CallID != "one" || n.Load() != 1 {
				t.Fatalf("err=%v outputs=%v calls=%d", err, reader.outputs, n.Load())
			}
		})
	}
}

func TestStreamReadFailureJoinsWorkers(t *testing.T) {
	for _, failure := range []string{"disconnect", "mismatch", "cancel"} {
		t.Run(failure, func(t *testing.T) {
			reg := streamRegistry(t)
			started, stopped := make(chan struct{}), make(chan struct{})
			reg.SetToolCallController(func(ctx context.Context, _ model.OutputFunctionCall, _ tool.ToolCallExecution) (model.InputFunctionCallOutput, error) {
				close(started)
				<-ctx.Done()
				close(stopped)
				return model.InputFunctionCallOutput{}, ctx.Err()
			})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			stream := scriptedReadStream(func(ctx context.Context, _ model.ModelRequest, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
				c := streamReadCall("one")
				if err := emit(doneRead(0, c)); err != nil {
					return nil, err
				}
				select {
				case <-started:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				if failure == "cancel" {
					cancel()
				}
				if failure == "disconnect" {
					return nil, errors.New("connection lost")
				}
				if failure == "mismatch" {
					c.Arguments = `{"path":"different"}`
				}
				return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{c}}, nil
			})
			a, _ := New(stream, reg)
			reader := readStream{agent: a, stream: stream, state: State{RunID: "run", RoundInvocationIDs: true, VisibleTools: []string{"read_file"}}}
			_, err := reader.StreamResponse(ctx, model.ModelRequest{}, nil)
			if err == nil || len(reader.outputs) != 0 {
				t.Fatal("invalid attempt accepted")
			}
			select {
			case <-stopped:
			default:
				t.Fatal("worker not joined")
			}
		})
	}
}

func TestStreamReadLegacyIdentity(t *testing.T) {
	c := streamReadCall("read")
	state := State{RunID: "run", PendingCalls: []model.OutputFunctionCall{c}}
	if id := toolInvocationID(state, graph.CallInfo{CallID: "old"}, 0, c); id != "old" {
		t.Fatal(id)
	}
	state.RoundInvocationIDs = true
	if id := toolInvocationID(state, graph.CallInfo{CallID: "new"}, 0, c); id != "run:lead:r0:0:read" {
		t.Fatal(id)
	}
}

func BenchmarkStreamReadOverlap(b *testing.B) {
	for _, early := range []bool{false, true} {
		b.Run(fmt.Sprintf("early=%t", early), func(b *testing.B) {
			reg := streamRegistry(b)
			var start time.Time
			var latency time.Duration
			var calls int
			reg.SetToolCallController(func(ctx context.Context, c model.OutputFunctionCall, run tool.ToolCallExecution) (model.InputFunctionCallOutput, error) {
				latency += time.Since(start)
				calls++
				time.Sleep(10 * time.Millisecond)
				return run()
			})
			stream := scriptedReadStream(func(ctx context.Context, _ model.ModelRequest, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
				c := streamReadCall("one")
				start = time.Now()
				if early {
					if err := emit(doneRead(0, c)); err != nil {
						return nil, err
					}
				}
				time.Sleep(10 * time.Millisecond)
				return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{c}}, nil
			})
			a, _ := New(stream, reg)
			state := State{RunID: "bench", RoundInvocationIDs: true, VisibleTools: []string{"read_file"}}
			reader := readStream{agent: a, stream: stream, state: state}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				_, err := reader.StreamResponse(b.Context(), model.ModelRequest{}, nil)
				if err != nil || reader.toolErr != nil {
					b.Fatalf("%v %v", err, reader.toolErr)
				}
				if len(reader.outputs) == 0 {
					if _, err := a.executeBusinessTool(b.Context(), state, streamReadCall("one"), "one"); err != nil {
						b.Fatal(err)
					}
				}
			}
			if calls != b.N {
				b.Fatalf("calls=%d", calls)
			}
			b.ReportMetric(float64(latency.Microseconds())/float64(b.N), "us/start")
		})
	}
}

func TestStreamReadInstructionChangePreservesPrefix(t *testing.T) {
	reg := streamRegistry(t)
	var n atomic.Int32
	reg.SetToolCallController(func(ctx context.Context, c model.OutputFunctionCall, run tool.ToolCallExecution) (model.InputFunctionCallOutput, error) {
		n.Add(1)
		return run()
	})
	requests := 0
	stream := scriptedReadStream(func(ctx context.Context, req model.ModelRequest, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
		requests++
		if requests == 1 {
			resp := &model.ModelResponse{Status: "completed"}
			for i, c := range []model.OutputFunctionCall{streamReadCall("one"), streamReadCall("two"), streamReadCall("three")} {
				if err := emit(doneRead(i, c)); err != nil {
					return nil, err
				}
				resp.Output = append(resp.Output, c)
			}
			return resp, nil
		}
		if requests != 2 || !strings.Contains(requestContextText(req), "nested guidance") {
			return nil, errors.New("new instructions lost")
		}
		var results []string
		for _, item := range req.Input.Items {
			if out, ok := item.(model.InputFunctionCallOutput); ok && out.Output.Text != nil {
				results = append(results, *out.Output.Text)
			}
		}
		if len(results) != 3 || !strings.Contains(results[0], "sample") || !strings.Contains(results[1], "skipped") || !strings.Contains(results[2], "skipped") {
			return nil, fmt.Errorf("unexpected results %q", results)
		}
		return teamTextResponse("done"), nil
	})
	a, err := NewWithOptions(stream, reg, AgentOptions{ProjectInstructionsForTool: func(_ context.Context, _ State, c model.OutputFunctionCall) ([]ProjectInstruction, error) {
		if c.CallID == "two" {
			return []ProjectInstruction{{Path: "src/AGENTS.md", Content: "nested guidance"}}, nil
		}
		return nil, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	store, _ := memory.New[State](graph.JSONClone[State])
	_, result, err := a.Start(t.Context(), "instruction", nil, model.NewResponseInputText("read"), TaskOptions{}, store, graph.Options{})
	if err != nil || result.Status != graph.StatusCompleted || n.Load() != 1 || requests != 2 {
		t.Fatalf("status=%v err=%v calls=%d requests=%d", result.Status, err, n.Load(), requests)
	}
}
