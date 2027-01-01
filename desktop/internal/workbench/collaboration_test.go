package workbench

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/local"
	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/afterlune/lune/desktop/internal/testservice"
)

func TestForkAndRunAgainLeaveSourceIntact(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1))
		messageReply(w, i, fmt.Sprintf("answer %d", i))
	}))
	t.Cleanup(server.Close)
	svc := testservice.Start(t, server.URL)
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	for i := 1; i <= 2; i++ {
		w.input.Set(fmt.Sprintf("question %d", i))
		w.send()
		waitUI(t, w, tt, func() bool {
			return w.canSubmit() && !w.busy() && w.view.Peek() != nil && len(w.rows.Peek()) >= 2*i && w.rows.Peek()[2*i-1].done.Peek()
		})
	}
	source := w.selected.Peek()
	before, err := client.CommittedHistory(t.Context(), w.peer, source)
	if err != nil || len(before.Entries) != 4 {
		t.Fatal("missing initial history", err)
	}
	w.forkThrough(w.rows.Peek()[1])
	tt.Advance(600 * time.Millisecond)
	if err := tt.Click("Fork session"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, w, tt, func() bool { return w.selected.Peek() != source && w.canSubmit() && len(w.rows.Peek()) == 2 })
	fork := w.selected.Peek()
	if w.rows.Peek()[1].text.Peek() != "answer 1" {
		t.Fatal("fork crossed the selected boundary")
	}
	w.transferMessage(w.rows.Peek()[1], true)
	tt.Advance(600 * time.Millisecond)
	if err := tt.Click("Open draft"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, w, tt, func() bool { return w.selected.Peek() != fork && w.canSubmit() })
	if w.input.Peek() != "question 1" || len(w.rows.Peek()) != 0 {
		t.Fatal("unexpected fresh draft", w.input.Peek())
	}
	after, err := client.CommittedHistory(t.Context(), w.peer, source)
	if err != nil || len(after.Entries) != 4 || after.Revision != before.Revision || calls.Load() != 2 {
		t.Fatal("source changed or submitted without consent", err)
	}
}

func TestTaskUpdatesDeduplicateAndClearUnread(t *testing.T) {
	w := New(platform.Bundle{}, "test", "")
	defer w.Close()
	w.target.dir = "one"
	w.selected.Set("s")
	now := time.Now()
	w.updates.start = now.Add(-time.Second)
	row := local.Task{Workspace: "one", SessionID: "s", ExecutionID: "e", Status: "running", Updated: now}
	w.observeTasks([]local.Task{row})
	if w.updates.count.Peek() != 1 || w.unread("one", "s") {
		t.Fatal("invalid initial state")
	}
	row.Waiting = "Approval"
	w.observeTasks([]local.Task{row})
	if !w.unread("one", "") || w.unread("other", "s") {
		t.Fatal("bad scope")
	}
	w.markRead()
	w.observeTasks(nil, "one")
	w.observeTasks([]local.Task{row})
	if w.unread("one", "s") {
		t.Fatal("repeated notification")
	}
	row.Waiting = ""
	row.Status = "completed"
	w.observeTasks([]local.Task{row})
	if !w.unread("one", "s") || w.updates.count.Peek() != 0 {
		t.Fatal("missing completion")
	}
}

func TestTeamUsesExecutionIdentityAndRetainedReceipts(t *testing.T) {
	v := &client.View{}
	v.LastResult.ExecutionID = "one"
	v.LastResult.Status = "completed"
	v.Session.UsageRequests = []client.UsageRecord{{AgentID: "lead/a", ExecutionID: "one", Model: "small"}, {AgentID: "lead/b", ExecutionID: "other"}}
	v.Session.UsageRequests[0].Usage.Output = 18
	var log traceLog
	log.appendPage([]client.TraceEvent{{Kind: "agent_started", Agent: "lead/a", Execution: "one", At: 100}, {Kind: "agent_finished", Agent: "lead/a", Execution: "one", At: 200, Status: "completed", Team: &client.AgentReport{Tools: []string{"read_file"}, Files: 2}}})
	rows := team(v, log, nil)
	if len(rows) != 2 || rows[1].tokens != 18 || rows[1].report.Files != 2 || !strings.Contains(rows[1].path[0], "read_file") {
		t.Fatal(rows)
	}
}
