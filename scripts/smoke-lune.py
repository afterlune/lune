"""Exercise an installed Lune with a local Responses fixture."""

import argparse
import http.server
import json
import os
import sqlite3
import subprocess
import tempfile
from contextlib import closing
import threading
from pathlib import Path

REPLY = "Lune smoke fixture completed."


class Model(http.server.BaseHTTPRequestHandler):
    requests = []
    incomplete = False

    def log_message(self, *_args):
        pass

    def output(self, request):
        return {"type": "message", "role": "assistant", "content": [
            {"type": "output_text", "text": REPLY},
        ]}

    def do_POST(self):
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.requests.append(request)
        response = {
            "id": f"response-{len(self.requests)}",
            "status": "incomplete" if self.incomplete else "completed",
            "output": [self.output(request)],
            "usage": {"input_tokens": 4, "output_tokens": 4},
        }
        if self.incomplete:
            response["incomplete_details"] = {"reason": "max_output_tokens"}
        self.send_response(200)
        if request.get("stream"):
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            events = [{"type": "response." + response["status"], "response": response}]
            if response["output"][0]["type"] == "message":
                events.insert(0, {"type": "response.output_text.delta", "delta": REPLY})
            for event in events:
                self.wfile.write(f"data: {json.dumps(event)}\n\n".encode())
            self.wfile.write(b"data: [DONE]\n\n")
        else:
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(json.dumps(response).encode())


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("--rollback", type=Path,
                        help="check a trusted fallback CLI against the new build's temporary session without repairing it")
    args = parser.parse_args()
    binary = args.binary.resolve()
    suffix = binary.suffix
    if not binary.with_name(f"lune-sandbox{suffix}").is_file():
        raise RuntimeError("the sandbox helper must be next to the application")
    with tempfile.TemporaryDirectory() as temporary, http.server.ThreadingHTTPServer(("127.0.0.1", 0), Model) as server:
        root = Path(temporary)
        settings = root / ".lune"
        workspace = root / "project"
        settings.mkdir(parents=True)
        workspace.mkdir()
        config = {
            "models": {
                "providers": {"mock": {"protocol": "responses", "baseURL": f"http://127.0.0.1:{server.server_port}"}},
                "profiles": {"mock": {"provider": "mock", "model": "fixture"}},
                "defaultProfile": "mock",
            },
            "runtime": {},
            "extensions": {},
        }
        (settings / "config.json").write_text(json.dumps(config), encoding="utf-8")
        worker = threading.Thread(target=server.serve_forever, daemon=True)
        worker.start()
        env = {**os.environ, "HOME": str(root), "USERPROFILE": str(root),
               "APPDATA": str(root / "legacy"), "XDG_CONFIG_HOME": str(root / "legacy")}

        def run(*args, expect_pause=False):
            result = subprocess.run(
                [str(binary), "-C", str(workspace), *args],
                env=env, capture_output=True, encoding="utf-8", errors="replace", timeout=30,
            )
            if expect_pause:
                if result.returncode == 0:
                    raise RuntimeError("CLI reported success after a truncated response")
                return
            if result.returncode != 0 or REPLY not in result.stdout:
                raise RuntimeError(f"Lune returned {result.returncode}\n{result.stdout}\n{result.stderr}")

        try:
            run("First task with Lune")
            if (workspace / ".lune").exists():
                raise RuntimeError("unexpected .lune directory created in workspace")
            dbpaths = sorted((settings / "workspaces").glob("*/lune-v8.db"))
            if len(dbpaths) != 1:
                raise RuntimeError(f"expected exactly 1 workspace lune-v8.db, found {dbpaths}")
            with closing(sqlite3.connect(dbpaths[0])) as db:
                session, = db.execute("SELECT id FROM sessions").fetchone()
            # A previous format in the same directory must never be opened or upgraded.
            previous = dbpaths[0].with_name("lune-v6.db")
            previous.write_bytes(b"previous-format-fixture")
            run("--session", session, "Reopen the earlier Lune task")
            if previous.read_bytes() != b"previous-format-fixture":
                raise RuntimeError("an older execution database was modified")
            if not any("First task with Lune" in json.dumps(item) for item in Model.requests[1:]):
                raise RuntimeError("the second process did not recover the first task")
            Model.incomplete = True
            before = len(Model.requests)
            run("--session", session, "Truncated reply", expect_pause=True)
            with closing(sqlite3.connect(dbpaths[0])) as db:
                paused, = db.execute("SELECT count(*) FROM turn_results WHERE status='paused'").fetchone()
            if paused != 1 or len(Model.requests) != before + 1:
                raise RuntimeError("a truncated response must pause without automatic retry")
            if args.rollback:
                # Never try the fallback against a real user directory. Use
                # the same read-only journal check as the offline CLI.
                for exe in (binary, args.rollback.resolve(), binary):
                    check = subprocess.run([exe, "session", "check", session, "-C", workspace],
                                           cwd=workspace, env=env, capture_output=True, text=True, timeout=30)
                    if (check.returncode or check.stdout.strip() != "session check passed"
                            or len(Model.requests) != before + 1):
                        raise RuntimeError(f"session check failed for {exe.name}. Keep the current installation.")
                print("Fallback CLI verified the new paused session offline.")
        finally:
            server.shutdown()
            worker.join()
    print("Lune completed a first task and reopened the session after restart.")


if __name__ == "__main__":
    main()
