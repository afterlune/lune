package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/settings"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/vt"
	"golang.org/x/sys/windows"
)

// Inspect the final grid, including blank cells. The raw ConPTY stream also
// contains old frames and cannot tell us if a menu or tool row was erased.
func TestSharedTerminalRedraw(t *testing.T) {
	exe := buildLuneExeForTest(t)
	t.Setenv("TERM", "")
	t.Setenv("TERM_PROGRAM", "vscode")
	t.Setenv("COLORTERM", "truecolor")
	t.Setenv("NO_COLOR", "")
	t.Setenv("CLICOLOR_FORCE", "1")
	var calls atomic.Int32
	finish := make(chan struct{})
	reply := sync.OnceFunc(func() { close(finish) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"id":"gpt-test"}]}`)
			return
		}
		var item any
		n := calls.Add(1)
		switch n {
		case 1, 2:
			path := "."
			if n == 2 {
				path = "demo.txt"
			}
			item = map[string]any{"type": "function_call", "call_id": fmt.Sprintf("read%d", n), "name": "read_file", "arguments": fmt.Sprintf(`{"path":%q,"start_line":1,"limit":200}`, path)}
		default:
			select {
			case <-finish:
			case <-r.Context().Done():
				return
			}
			item = map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": "finished reading"}}}
		}
		data, _ := json.Marshal(map[string]any{"id": fmt.Sprintf("mock%d", n), "status": "completed", "output": []any{item}, "usage": map[string]int{"input_tokens": 100, "output_tokens": 10}})
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":%s}\n\ndata: [DONE]\n\n", data)
	}))
	defer srv.Close()
	ws := createMockWorkspaceWithServer(t, srv.URL)
	if err := os.WriteFile(filepath.Join(ws, "demo.txt"), []byte("demo\n"), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := settings.OpenUser()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	_, waitForService := startTestLocalService(t, store, 2*time.Second)
	defer waitForService()
	defer reply()

	const cols, rows = 296, 32
	runTUIConsole(t, exe, ws, windows.Coord{X: cols, Y: rows}, func(in *os.File, output *safeBuffer, hpc windows.Handle) {
		em := vt.NewEmulator(cols, rows)
		defer em.Close()
		go io.Copy(io.Discard, em)
		offset := 0
		wait := func(label string, ready func(string) bool) string {
			t.Helper()
			deadline := time.Now().Add(8 * time.Second)
			for time.Now().Before(deadline) {
				data := output.String()
				if len(data) > offset {
					if _, err := em.Write([]byte(data[offset:])); err != nil {
						t.Fatal(err)
					}
					offset = len(data)
				}
				screen := ansi.Strip(em.Render())
				if ready(screen) {
					return screen
				}
				time.Sleep(20 * time.Millisecond)
			}
			t.Fatalf("terminal did not reach %s (cursor %v)", label, em.CursorPosition())
			return ""
		}
		send := func(keys string) {
			t.Helper()
			if _, err := in.WriteString(keys); err != nil {
				t.Fatal(err)
			}
		}
		see := func(text string) string {
			t.Helper()
			return wait(text, func(s string) bool { return strings.Contains(s, text) })
		}
		see("›")
		send("/")
		see("› /new")
		for _, cmd := range []string{"exit", "help", "thought", "shortcuts", "status", "rewind"} {
			send("\x1b[A")
			see("› /" + cmd)
		}
		send("\x1b[B")
		see("› /status")
		send("\x1b[B")
		menu := see("› /shortcuts")
		if !strings.Contains(menu, "  /rewind ") || !strings.Contains(menu, "  /status ") || em.CursorPosition().X != 4 {
			t.Fatal("autocomplete columns shifted")
		}
		send("\x1b")
		wait("closed menu", func(s string) bool { return !strings.Contains(s, "/shortcuts") })
		send("p")
		see("/ps ")
		send("\x1b[B")
		see("› /permissions")
		send("\r")
		see("Permission mode")
		send("\x1b[B")
		perm := see("› Plan ")
		if strings.Contains(perm, "background processes") || strings.Contains(perm, "/ps ") {
			t.Fatal("autocomplete leaked into permission panel")
		}
		send("\x1b")
		wait("closed permissions", func(s string) bool { return !strings.Contains(s, "Permission mode") })
		send("你好\r")
		see("Read demo.txt")
		reply()
		const header = "Explored 1 directory, 1 file"
		closed := func() int {
			t.Helper()
			text := wait("collapsed tools", func(s string) bool {
				return strings.Contains(s, "› "+header) && strings.Contains(s, "finished reading")
			})
			if strings.Contains(text, "Listed .") || strings.Contains(text, "Read demo.txt") || strings.Count(text, header) != 1 {
				t.Fatal("tool detail outside collapsed group")
			}
			y := -1
			for i, line := range strings.Split(text, "\n") {
				if strings.Contains(line, "› 你好") {
					for _, row := range []int{i - 1, i + 1} {
						for x := 0; x < em.Bounds().Dx()-4; x++ {
							cell := em.CellAt(x, row)
							if cell == nil || cell.Style.Bg == nil || strings.TrimSpace(cell.Content) != "" {
								t.Fatalf("damaged message padding at %d,%d", x, row)
							}
						}
					}
				}
				if strings.Contains(line, header) {
					y = i
				}
			}
			if y < 0 || !strings.Contains(text, "› 你好") {
				t.Fatal("lost user message or tool header")
			}
			return y
		}
		click := func(y int) { send(fmt.Sprintf("\x1b[<0;3;%dM\x1b[<0;3;%dm", y+1, y+1)) }
		for range 20 {
			y := closed()
			click(y)
			see("⌄ " + header)
			see("Read demo.txt")
			click(y)
		}
		closed()
		for _, size := range []windows.Coord{{X: 90, Y: 26}, {X: cols, Y: rows}} {
			em.Resize(int(size.X), int(size.Y))
			if err := windows.ResizePseudoConsole(hpc, size); err != nil {
				t.Fatal(err)
			}
			wait("resized composer", func(s string) bool {
				return em.CursorPosition().Y == int(size.Y)-4 && strings.Contains(s, strings.Repeat("─", int(size.X)-4))
			})
			closed()
		}
		if calls.Load() != 3 {
			t.Fatalf("redraw triggered new model requests: %d", calls.Load())
		}
	})
}
