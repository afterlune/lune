"""Run the Linux TUI with its real service and an offline Responses fixture."""
import base64
import http.server
import json
import os
from pathlib import Path
import pty
import runpy
import select
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time

fixture = runpy.run_path(str(Path(__file__).with_name("smoke-lune.py")))
Base, reply = fixture["Model"], fixture["REPLY"]


class Model(Base):
    title_observed = threading.Event()

    def do_POST(self):
        if len(self.requests) != 9:
            return super().do_POST()
        # Drop one stream after a visible delta, before response.completed.
        self.requests.append(json.loads(self.rfile.read(int(self.headers["Content-Length"]))))
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        self.wfile.write(b'data: {"type":"response.output_text.delta","delta":"uncommitted-draft"}\n\n')
        self.wfile.flush()
        self.close_connection = True

    def output(self, request):
        step = len(self.requests)
        if step == 1:
            self.title_observed.wait(timeout=12)
            name, args = "command", {"command": "true"}
        elif step == 2:
            name, args = "command", {"command": "exit 7"}
        elif step == 3:
            name, args = "command", {"tty": True, "command": 'printf "value> "; read a; echo "received:$a"'}
        elif step == 4:
            name, args = "ask_user", {"questions": [{"id": "color", "question": "Select fixture color",
                                                      "options": [{"label": "cobalt"}, {"label": "green"}]}]}
        elif step == 5:
            name, args = "select_tool_category", {"category": "command"}
        elif step == 6:
            page = result(request, 3)
            name, args = "command_input", {"command_id": page["command"]["id"],
                                          "revision": page["screen"]["revision"], "text": "cobalt\r"}
        elif step == 8:
            name, args = "edit_file", {"path": "note.txt", "edits": [{"old_text": "previous", "new_text": "changed"}]}
        else:
            return super().output(request)
        return {"type": "function_call", "call_id": f"tool-{step}", "name": name, "arguments": json.dumps(args)}


def result(request, number):
    item = next(i for i in request["input"] if i.get("type") == "function_call_output" and i["call_id"] == f"tool-{number}")
    return json.loads(item["output"])


def check_terminal_copy(binary, project, env):
    # The service is headless. Only the attached client knows it is over SSH.
    # Capture the OSC bytes in a private PTY, never the user's clipboard.
    master, slave = pty.openpty()
    marker = "Lune 剪贴板 123".encode()
    expected = b"\x1b]52;c;" + base64.b64encode(marker) + b"\x07"

    def receive(needle):
        deadline = time.monotonic() + 5
        data = bytearray()
        while needle not in data:
            left = deadline - time.monotonic()
            if left <= 0 or not select.select([master], [], [], left)[0]:
                raise RuntimeError("Missing terminal output in clipboard check")
            data.extend(os.read(master, 65536))

    try:
        with subprocess.Popen([binary, "--tui"], cwd=project, env={**env, "SSH_CONNECTION": "fixture"},
                              stdin=slave, stdout=slave, stderr=slave) as client:
            try:
                receive(b"fixture")
                os.write(master, marker)
                receive(b"123")
                os.write(master, b"\x07\x03")  # Ctrl+G, Ctrl+C
                receive(expected)
            finally:
                client.terminate()
                try:
                    client.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    client.kill()
    finally:
        os.close(master)
        os.close(slave)


def exercise(binary, root, server):
    settings = root / ".lune"
    settings.mkdir()
    project = root / "workspace"
    project.mkdir()
    note = project / "note.txt"
    note.write_bytes(b"previous\r\n")
    config = {"models": {
        "providers": {"mock": {"protocol": "responses", "baseURL": f"http://127.0.0.1:{server.server_port}"}},
        "profiles": {k: {"provider": "mock", "model": k} for k in ("fixture", "alternate")},
        "defaultProfile": "fixture",
    }, "extensions": {}, "runtime": {}}
    (settings / "config.json").write_text(json.dumps(config))
    env = {"HOME": str(root), "PATH": os.environ["PATH"], "LANG": "C.UTF-8", "TERM": "xterm-256color"}

    def tmux(*args, check=True):
        return subprocess.run(["tmux", "-S", str(root / "tmux"), "-f", "/dev/null", *args],
                              env=env, cwd=project, timeout=5, capture_output=True, text=True, check=check).stdout

    def wait(condition):
        for _ in range(100):
            if condition():
                return
            time.sleep(.1)
        raise RuntimeError("UI state was not reached: " + tmux("capture-pane", "-p", check=False)[:1500])

    def visible(value):
        wait(lambda: value in tmux("capture-pane", "-p"))

    def pane_title():
        return tmux("display-message", "-p", "#{pane_title}").strip()

    def title(expected):
        wait(lambda: pane_title() == expected)

    def running_title():
        value = pane_title()
        if value.endswith(" · verify first session | workspace") and value[0] in "⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏":
            frames.add(value[0])
            clocks.add(value.split()[1])
        return len(frames) >= 2 and len(clocks) >= 2

    def send(text):
        tmux("send-keys", "-l", text)
        tmux("send-keys", "Enter")

    with subprocess.Popen([binary, "__local-service"], cwd=project, env=env) as service:
        try:
            wait(lambda: (settings / "local" / "service.sock").exists())
            check_terminal_copy(binary, project, env)
            tmux("new-session", "-d", "-x", "105", "-y", "36", str(binary), "--tui", "-p", "full-access")
            visible("fixture")
            title("Lune | workspace")
            frames, clocks = set(), set()
            send("verify first session")
            try:
                wait(running_title)
            finally:
                Model.title_observed.set()
            visible("1. Allow once")
            title("⚿ Approve · verify first session | workspace")
            if len(Model.requests) != 3:
                raise RuntimeError("unexpected action before the terminal approval")
            tmux("send-keys", "1")
            visible("Select fixture color")
            dbfile, = settings.glob("workspaces/*/lune-v8.db")
            db = sqlite3.connect(dbfile.as_uri() + "?mode=ro", uri=True)
            try:
                wait(lambda: db.execute("SELECT count(*) FROM queued_turn_inputs WHERE status='paused'").fetchone()[0] == 1)
                if db.execute("SELECT count(*) FROM session_documents WHERE namespace='lune.command' AND json_extract(data,'$.info.status')='running'").fetchone()[0] != 1:
                    raise RuntimeError("terminal did not survive the task pause")
                paused, = db.execute("SELECT session_id FROM queued_turn_inputs WHERE status='paused'").fetchone()
            finally:
                db.close()
            # Simulate closing the terminal window with no graceful TUI shutdown.
            tmux("kill-session")
            wait(lambda: not tmux("list-sessions", check=False))
            tmux("new-session", "-d", "-x", "105", "-y", "36", str(binary), "--tui", "--session", paused)
            visible("Select fixture color")
            title("? Input · verify first session | workspace")
            tmux("send-keys", "Enter")
            # The answer can stream before the turn settles. Commands sent
            # while busy may be submitted as follow-up input instead.
            visible(reply)
            wait(lambda: "Esc interrupt" not in tmux("capture-pane", "-p"))
            title("verify first session | workspace")
            send("/title 终端测试")
            title("终端测试 | workspace")
            final = Model.requests[-1]
            if result(final, 1)["output"] != "" or result(final, 1)["command"]["exit_code"] != 0:
                raise RuntimeError("empty output was not preserved")
            if result(final, 2)["command"] != {"status": "failed", "exit_code": 7}:
                raise RuntimeError("nonzero exit was lost")
            if "received:cobalt" not in result(final, 6)["output"]:
                raise RuntimeError("input was not delivered to the approved terminal")
            tmux("resize-window", "-x", "84", "-y", "24")
            visible(reply)
            send("/model alternate")
            visible("Model · alternate")
            send("/new")
            wait(lambda: reply not in tmux("capture-pane", "-p"))
            title("Lune | workspace")
            visible("alternate")
            send("verify second session")
            visible(reply)
            title("verify second session | workspace")
            if len(Model.requests) != 9 or "verify first session" in json.dumps(Model.requests[-1]):
                raise RuntimeError("incorrect request count or history leaked across sessions")
            if [req["model"] for req in Model.requests] != ["fixture"] * 7 + ["alternate"] * 2:
                raise RuntimeError("selected model did not carry over to the new session")
            dbfile, = settings.glob("workspaces/*/lune-v8.db")
            db = sqlite3.connect(dbfile.as_uri() + "?mode=ro", uri=True)
            try:
                wait(lambda: db.execute("select count(distinct session_id) from turn_results where status='completed'").fetchone()[0] == 2)
                session, execution = db.execute("select session_id,execution_id from task_changes where path='note.txt' and visible=1").fetchone()
            finally:
                db.close()
            if note.read_bytes() != b"changed\r\n":
                raise RuntimeError("edit did not preserve CRLF")
            restore = [binary, "isolate", "restore", session, execution, "note.txt"]
            master, slave = pty.openpty()
            try:
                os.write(master, b"yes\n")
                subprocess.run(restore, env=env, cwd=project, stdin=slave, timeout=5, check=True, stdout=subprocess.PIPE)
                if note.read_bytes() != b"previous\r\n":
                    raise RuntimeError("did not restore the exact preimage")
                # Even an external edit returning to the same bytes has a different revision.
                note.write_bytes(b"changed\r\n")
                os.write(master, b"yes\n")
                repeated = subprocess.run(restore, env=env, cwd=project, stdin=slave, timeout=5, capture_output=True)
                if not repeated.returncode or note.read_bytes() != b"changed\r\n":
                    raise RuntimeError("restore overwrote an intervening change")
            finally:
                os.close(slave)
                os.close(master)
            send("/new")
            title("Lune | workspace")
            send("/recovery")
            visible("Model recovery")
            tmux("send-keys", "4")
            visible("› 4. auto")
            tmux("send-keys", "Enter")
            visible("Recovery · auto")
            send("recover interrupted stream")
            visible("Retrying in")
            if "uncommitted-draft" in tmux("capture-pane", "-p"):
                raise RuntimeError("interrupted stream was not cleared")
            visible(reply)
            title("recover interrupted stream | workspace")
            if len(Model.requests) != 11 or "uncommitted-draft" in json.dumps(Model.requests[-1]):
                raise RuntimeError("retry reused a partial response or issued duplicate requests")
            send("/exit")
            wait(lambda: not tmux("list-sessions", check=False))
        finally:
            tmux("kill-server", check=False)
            service.terminate()
    print(json.dumps({"task": "tui", "requests": len(Model.requests), "verified": True}))


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as tmp, http.server.ThreadingHTTPServer(("127.0.0.1", 0), Model) as server:
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            exercise(Path(sys.argv[1]).resolve(), Path(tmp), server)
        finally:
            server.shutdown()
            thread.join()
