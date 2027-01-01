#!/usr/bin/env python3
"""Check native file and command tools using a scripted loopback provider on Linux.

Provide a dedicated bundle with an executable named lune, ke, pi, dsh or
codex at its root. Include runtime dependencies in the bundle. A launcher
may refer to this directory as /bundle. No model login is needed. The
workspace, user state and network namespace are fresh for each case.
The driver supplies the solution and checks tool feedback and final bytes.
These results measure integration, not autonomous reasoning or token cost.
Use harness_matrix.py compare on the resulting reports.
"""
import argparse
import http.server
import json
import os
from pathlib import Path
import secrets
import shlex
import shutil
import socket
import subprocess
import sys
import tempfile
import threading


def steps(client, case):
    def read(path, expected):
        if client == "codex":
            return "exec_command", {"cmd": "cat -- " + shlex.quote(path)}, expected
        if client == "ke":
            return "read_file", {"input": path}, expected
        if client == "dsh":
            return "read", {"file_path": "/work/" + path}, expected
        return "read" if client == "pi" else "read_file", {"path": path}, expected

    for path, text in sorted(case["files"].items()):
        yield read(path, text)
    for path, text in sorted(case["filesExact"].items()):
        if client == "ke":
            if path in case["files"]:
                yield "edit_file", {"path": path, "old": case["files"][path], "text": text}, None
            else:
                yield "create_file", {"path": path, "text": text}, None
        elif client == "codex":
            cmd = "printf '%s' " + shlex.quote(text) + " > " + shlex.quote(path)
            yield "exec_command", {"cmd": cmd}, None
        elif client == "dsh":
            yield "write", {"file_path": "/work/" + path, "content": text}, None
        else:
            yield "write" if client == "pi" else "write_file", {"path": path, "content": text}, None
        yield read(path, text)


def feedback(request, call_id):
    def flatten(value):
        if isinstance(value, list):
            return "\n".join(map(flatten, value))
        if isinstance(value, dict):
            return flatten(value.get("text", value.get("content", "")))
        return str(value)

    for item in reversed(request.get("input", request.get("messages", []))):
        if item.get("type") == "function_call_output" and item.get("call_id") == call_id:
            return flatten(item["output"])
        parts = item.get("content")
        if isinstance(parts, list):
            for part in parts:
                if part.get("type") == "tool_result" and part.get("tool_use_id") == call_id:
                    return "" if part.get("is_error") else flatten(part)
    return ""


def responses(model, call_id, action, answer):
    if action:
        name, args, _ = action
        item = dict(type="function_call", name=name, arguments=json.dumps(args), call_id=call_id)
        empty = {"arguments": ""}
    else:
        item = dict(type="message", role="assistant", content=[dict(type="output_text", text=answer, annotations=[])])
        empty = {"content": []}
    item.update(id="item_" + call_id, status="completed")
    result = dict(id="resp_" + call_id, model=model, object="response", status="completed", output=[item])
    yield dict(type="response.created", response={**result, "status": "in_progress", "output": []})
    yield dict(type="response.output_item.added", output_index=0, item={**item, **empty, "status": "in_progress"})
    ref = dict(item_id=item["id"], output_index=0)
    if action:
        yield dict(type="response.function_call_arguments.delta", delta=item["arguments"], **ref)
        yield dict(type="response.function_call_arguments.done", arguments=item["arguments"], **ref)
    else:
        ref["content_index"] = 0
        yield dict(type="response.content_part.added", part={**item["content"][0], "text": ""}, **ref)
        yield dict(type="response.output_text.delta", delta=answer, **ref)
        yield dict(type="response.output_text.done", text=answer, **ref)
        yield dict(type="response.content_part.done", part=item["content"][0], **ref)
    yield dict(type="response.output_item.done", output_index=0, item=item)
    yield dict(type="response.completed", response=result)


def messages(model, call_id, action, answer):
    msg = dict(type="message", id="msg_" + call_id, model=model, role="assistant", content=[],
               usage={"input_tokens": 0, "output_tokens": 0}, stop_reason=None)
    yield dict(type="message_start", message=msg)
    if action:
        name, args, _ = action
        block = dict(type="tool_use", id=call_id, name=name, input={})
        delta = dict(type="input_json_delta", partial_json=json.dumps(args))
    else:
        block = dict(type="text", text="")
        delta = dict(type="text_delta", text=answer)
    yield dict(type="content_block_start", index=0, content_block=block)
    yield dict(type="content_block_delta", index=0, delta=delta)
    yield dict(type="content_block_stop", index=0)
    yield dict(type="message_delta", delta={"stop_reason": "tool_use" if action else "end_turn",
                                           "stop_sequence": None}, usage={"output_tokens": 0})
    yield dict(type="message_stop")


class Provider(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        server = self.server
        if (self.headers.get("Authorization") != "Bearer " + server.key
                and self.headers.get("x-api-key") != server.key):
            self.send_error(401)
            return
        size = int(self.headers.get("Content-Length", "0"))
        if not 0 < size < 4 << 20:
            self.send_error(413)
            return
        request = json.loads(self.rfile.read(size))
        if not request.get("stream") and not hasattr(server, "respond"):
            self.send_error(400)
            return
        with server.lock:
            if not request.get("tools") and "Generate the session title" in str(request.get("messages", [])):
                server.auxiliary += 1
                call_id, action, answer = "title", None, "File task"
            elif hasattr(server, "respond"):
                call_id, action, answer = server.respond(request, size)
            else:
                i = server.attempts
                if i > len(server.steps):
                    self.send_error(400)
                    return
                if i:
                    expected = server.steps[i - 1][2]
                    text = feedback(request, f"call_{i}")
                    if not text or (expected and any(line.strip() not in text for line in expected.splitlines())):
                        server.missing = True
                server.attempts += 1
                call_id = f"call_{i + 1}"
                action = server.steps[i] if i < len(server.steps) else None
                answer = server.answer
        encode = messages if self.path.endswith("/messages") else responses
        self.send_response(200)
        if not request.get("stream"):
            body = list(encode(request["model"], call_id, action, answer))[-1]["response"]
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(json.dumps(body).encode())
            return
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        for event in encode(request["model"], call_id, action, answer):
            self.wfile.write(("event: " + event["type"] + "\ndata: " + json.dumps(event) + "\n\n").encode())


def launch(client, task, url, key, timeout, session=None):
    env = dict(HOME="/home", PATH="/bundle:/bin:/usr/bin", LANG="C.UTF-8", TERM="dumb",
               USER="tester", NO_COLOR="1", RUNNER_KEY=key, GIT_CONFIG_NOSYSTEM="1")
    if client == "lune":
        Path("/home/.lune").mkdir(exist_ok=True)
        config = {"models": {"providers": {"mock": {"protocol": "responses", "baseURL": url, "apiKeyEnv": "RUNNER_KEY"}},
                             "profiles": {"main": {"provider": "mock", "model": "fixture"}},
                             "defaultProfile": "main"}, "runtime": {}}
        Path("/home/.lune/config.json").write_text(json.dumps(config))
        args = ["--permission", "workspace"]
        if session:
            args.extend(["--session", session])
    elif client == "ke":
        env.update(KE_MODEL="fixture", KE_API_KEY=key, KE_PROTOCOL="responses", KE_MODE="workspace", KE_BASE_URL=url)
        args = ["run"]
    elif client == "pi":
        env.update(PI_CODING_AGENT_DIR="/home", PI_OFFLINE="1", PI_SKIP_VERSION_CHECK="1")
        Path("/home/models.json").write_text(json.dumps({"providers": {"mock": {
            "baseUrl": url, "api": "openai-responses", "apiKey": "$RUNNER_KEY", "models": [{"id": "fixture"}]}}}))
        args = ["-p", "--provider", "mock", "--model", "fixture", "--thinking", "off"]
    elif client == "dsh":
        env.update(DSH_HOME="/home/.dsh", DEEPSEEK_API_KEY=key, DEEPSEEK_BASE_URL=url)
        args = ["headless", "--permission-mode", "workspace-write"]
    elif client == "codex":
        env.update(CODEX_HOME="/home")
        Path("/home/config.toml").write_text('model_provider="mock"\nmodel="fixture"\n[model_providers.mock]\n'
            f'name="mock"\nbase_url="{url}"\nenv_key="RUNNER_KEY"\nwire_api="responses"\n')
        args = ["exec", "--ephemeral", "--skip-git-repo-check", "--sandbox", "workspace-write",
                "--color", "never", "-o", "/home/answer"]
    with tempfile.TemporaryFile() as output:
        if task is None:
            args.append("--cli")
            stdin = {"input": b"/compact\n/exit\n"}
        else:
            args.append(task)
            stdin = {"stdin": subprocess.DEVNULL}
        result = subprocess.run(["/bundle/" + client, *args], **stdin, env=env,
                                stdout=output, stderr=subprocess.DEVNULL, timeout=timeout)
        output.seek(0)
        if client == "codex" and Path("/home/answer").is_file():
            with open("/home/answer", "rb") as answer:
                return result.returncode, answer.read(4097)
        return result.returncode, output.read(4097)


def log_steps(restart, compact):
    # The scripted model knows the literal, never the offset or expected value.
    first = yield ("command", {"command": "python3 -m unittest emit_log", "yield_time_ms": 5000}, None)
    if restart:
        first = None
        yield None
        if compact:
            yield None  # second turn forms the working tail
            yield None  # intentionally lossy summary
    yield ("select_tool_category", {"category": "command", "tools": ["command_status"]}, None)
    if restart:
        refs = yield ("command_status", {}, None)
        handle = json.loads(refs)["commands"][0]["command_id"]
    else:
        handle = json.loads(first)["command"]["id"]
    args = {"command_id": handle, "find": "QUOTA="}
    while True:
        body = yield ("command_status", dict(args), None)
        next_hit = json.loads(body)["search"].get("next")
        if next_hit is None:
            break
        args["cursor"] = next_hit
    yield None


def exercise_log(server, case, timeout):
    import random
    import sqlite3
    # Separate seeds exercise early, middle and late positions reproducibly.
    kind, seed, restart = case["probe"], case["seed"], case["restart"]
    rng = random.Random(seed)
    rows = 14000 if kind == "discarded" else 1200
    data = bytearray(b"".join(rng.randbytes(48).hex()[:95].encode() + b"\n" for _ in range(rows)))
    data[:5], data[-6:] = b"START", b"FINAL\n"
    hits = []
    if kind != "missing":
        pos = rng.randrange(80 + 350 * (seed % 3), 350 + 350 * (seed % 3)) * 96
        for i in range(2 if kind == "repeat" else 1):
            evidence = b"QUOTA=" + rng.randbytes(8).hex().encode()
            at = pos + 96 * i
            data[at:at + len(evidence)] = evidence
            if kind != "discarded":
                hits.append((at, evidence.decode()))
    Path("log.bin").write_bytes(data)
    Path("emit_log.py").write_text(
        "import sys\nfrom pathlib import Path\n"
        "with open('starts', 'a') as f: f.write('x')\n"
        "sys.stdout.buffer.write(Path('log.bin').read_bytes())\nraise SystemExit(7)\n")

    compact = kind == "compact"
    steps = log_steps(restart, compact)
    sizes, outputs = [], []

    def respond(request, size):
        i = len(sizes)
        if i > 8 or not request.get("stream") and not (compact and i == 3):
            raise ValueError("unexpected log request")
        sizes.append(size)
        if compact and i == 4:
            text = json.dumps(request["input"])
            if "Earlier conversation summary" not in text or json.loads(outputs[0])["command"]["id"] in text:
                raise RuntimeError("expected a real compaction that discarded the original handle")
        value = feedback(request, f"log_{i}")
        if value:
            outputs.append(value)
        call = steps.send(value or None)
        if call and call[0] == "command_status":
            status = next(t for t in request["tools"] if t.get("name") == call[0])
            if not {"find", "before"} <= status["parameters"]["properties"].keys():
                raise RuntimeError("status controls were not discoverable")
        return f"log_{i+1}", call, "checked"

    server.respond = respond
    session = None
    prompts = ["Run and inspect the fixture."]
    if compact:
        prompts[0] += " build context" * 1400
        prompts.extend(["End the initial investigation.", None])
    if restart:
        prompts.append("Inspect the original QUOTA diagnostics.")
    for turn, prompt in enumerate(prompts):
        code, answer = launch("lune", prompt, f"http://127.0.0.1:{server.server_port}", server.key, timeout, session)
        expected = b"Compacted" if prompt is None else b"checked"
        if code or expected not in answer:
            raise RuntimeError(f"command log probe did not finish at turn {turn} with {len(sizes)} requests")
        if restart and not turn:
            db, = Path("/home/.lune/workspaces").glob("*/lune-v8.db")
            with sqlite3.connect(f"file:{db}?mode=ro", uri=True) as conn:
                [(session,)] = conn.execute("SELECT id FROM sessions").fetchall()

    # Only the independent checks below can see the expected positions.
    preview = json.loads(outputs[0])
    pages = [json.loads(v) for v in outputs[2 + int(restart):]]
    if (Path("starts").read_text() != "x" or server.auxiliary or len(pages) != max(1, len(hits))
            or len(sizes) != 3 + len(pages) + 2 * int(restart) + 2 * int(compact)
            or any(len(out.encode()) > 8192 for out in outputs)
            or "QUOTA=" in preview["output"] or "START" not in preview["output"] or "FINAL" not in preview["output"]
            or preview["command"]["exit_code"] != 7):
        raise RuntimeError("invalid execution, preview or request count")
    for i, page in enumerate(pages):
        search = page["search"]
        if page["command"] != preview["command"] or page.get("truncated", False) != (kind == "discarded"):
            raise RuntimeError("command identity or retention changed")
        if not hits:
            if search["match"] is not None or page["output"] or bool(page.get("gap")) != (kind == "discarded"):
                raise RuntimeError("unsubstantiated result")
            if kind == "discarded" and not (page["gap"]["from"] <= pos < page["gap"]["to"]):
                raise RuntimeError("retention gap does not cover the lost evidence")
            continue
        at, evidence = hits[i]
        if (search["match"] != {"from": at, "to": at + len(b"QUOTA=")} or evidence not in page["output"]
                or page["output"].encode() != data[page.get("cursor", 0):page["next_cursor"]]
                or search.get("next") != (hits[i + 1][0] if i + 1 < len(hits) else None)):
            raise RuntimeError("incorrect command evidence")
    if len(hits) == 1 and sizes[-1] > 20 * 1024:
        raise RuntimeError("single match request exceeded 20 KiB")
    print(json.dumps(dict(task="command-log", case=kind, seed=seed, restart=restart, verified=True,
                          requests=len(sizes), searches=len(pages), lastBytes=sizes[-1], requestBytes=sum(sizes))))


def exercise():
    # Only invoked by the isolated interpreter below. No credentials, model
    # cache, working tree or listening network from the host are mounted.
    if socket.if_nameindex() != [(1, "lo")] or os.getcwd() != "/work":
        sys.exit("expected an isolated network and workspace")
    case = json.load(sys.stdin)
    client = sys.argv[1]
    for path, text in case.get("files", {}).items():
        if Path(path).is_absolute() or ".." in Path(path).parts:
            sys.exit("invalid fixture path")
        Path(path).parent.mkdir(exist_ok=True, parents=True)
        Path(path).write_bytes(text.encode())
    with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Provider) as server:
        server.key, server.lock = secrets.token_hex(24), threading.Lock()
        server.attempts, server.missing, server.auxiliary = 0, False, 0
        thread = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": .05}, daemon=True)
        thread.start()
        try:
            if "probe" in case:
                return exercise_log(server, case, int(sys.argv[2]))
            server.steps = list(steps(client, case))
            server.answer = case.get("responseExact", "done")
            rc, answer = launch(client, case["input"], f"http://127.0.0.1:{server.server_port}", server.key, int(sys.argv[2]))
        except subprocess.TimeoutExpired:
            if "probe" in case:
                raise
            rc, answer = 124, b""
        finally:
            server.shutdown()
            thread.join()
        checked = subprocess.run(["/check", "check", "--id", case["id"], "--workspace", "/work"],
                                 input=answer, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        status = "passed" if (not rc and not checked.returncode and not server.missing
                              and server.attempts == len(server.steps) + 1) else "failed"
        print(json.dumps(dict(status=status, completed=rc == 0, requests=server.attempts, auxiliaryRequests=server.auxiliary,
                              missingFeedback=server.missing, exitCode=rc, verified=not checked.returncode)))


def isolated(client, bundle, timeout, checker=None):
    cmd = ["bwrap", "--unshare-all", "--die-with-parent", "--new-session", "--clearenv",
           "--ro-bind", "/usr/lib", "/usr/lib", "--ro-bind-try", "/usr/lib64", "/usr/lib64",
           "--ro-bind", "/usr/share", "/usr/share", "--ro-bind", "/usr/bin", "/bin",
           "--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64",
           "--ro-bind", shutil.which("bwrap"), "/usr/bin/bwrap", "--symlink", "/bin/env", "/usr/bin/env",
           "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--tmpfs", "/home",
           "--tmpfs", "/work", "--chdir", "/work", "--ro-bind", bundle, "/bundle",
           "--ro-bind", Path(__file__).resolve(), "/driver.py",
           "/bin/python3", "-I", "-B", "-c", "import runpy; runpy.run_path('/driver.py')['exercise']()", client, str(timeout)]
    if checker:
        cmd[1:1] = ["--ro-bind", checker, "/check"]
    return cmd


def main():
    from harness_matrix import BENCH, ROOT, template, workload
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("client", choices=["lune", "ke", "codex", "pi", "dsh"])
    parser.add_argument("--bundle", type=Path, required=True)
    parser.add_argument("--command-logs", action="store_true", help="check Lune log discovery and literal reads, outside the shared matrix")
    parser.add_argument("--build", help="source commit or release ID")
    parser.add_argument("--out", type=Path)
    args = parser.parse_args()
    bundle = args.bundle.resolve(strict=True)
    if (bundle in (Path("/"), Path.home(), ROOT) or not os.access(bundle / args.client, os.X_OK)
            or not shutil.which("bwrap") or sys.platform != "linux"):
        parser.error("requires Linux Bubblewrap and a dedicated client bundle")
    if args.command_logs:
        if args.client != "lune" or args.out or args.build:
            parser.error("--command-logs requires only lune and --bundle")
        cmd = isolated(args.client, bundle, 60)
        for restart in (False, True):
            probes = [("unique", 0), ("unique", 1), ("unique", 2), ("repeat", 3), ("missing", 4), ("discarded", 5)]
            if restart:
                probes.append(("compact", 6))
            for kind, seed in probes:
                case = dict(probe=kind, seed=seed, restart=restart)
                data = subprocess.check_output(cmd, input=json.dumps(case).encode(), timeout=130)
                print(data.decode().strip(), flush=True)
        return 0
    if not args.build or not args.out:
        parser.error("--build and --out are required for the shared matrix")
    if args.out.exists():
        parser.error("use a new report path")
    report = template(workload())
    report.update(harness=args.client, build=args.build, kind="offline", model="scripted")
    tasks = json.loads((ROOT / BENCH / "testdata/projects.json").read_bytes())
    with tempfile.TemporaryDirectory() as tmp:
        checker = Path(tmp) / "check"
        subprocess.run(["go", "build", "-trimpath", "-o", checker, BENCH], check=True, cwd=ROOT)
        cmd = isolated(args.client, bundle, report["timeoutSeconds"], checker)
        results = {row["id"]: row for row in report["cases"]}
        for row in results.values():
            row["status"] = "not_run"
        for case in tasks:
            data = subprocess.check_output(cmd, input=json.dumps(case).encode(), timeout=report["timeoutSeconds"] + 10)
            row = results[case["id"]]
            row.update(json.loads(data))
            print(case["id"], row["status"], file=sys.stderr)
    with args.out.open("x", encoding="utf-8") as stream:
        json.dump(report, stream, indent=2)
    return int(any(row["status"] == "failed" for row in report["cases"]))


if __name__ == "__main__":
    sys.exit(main())
