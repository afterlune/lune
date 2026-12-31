#!/usr/bin/env python3
"""Start a packaged Lune window against an offline, disposable session service."""

import argparse
from contextlib import closing
import ctypes as c
import http.server
import json
import os
from pathlib import Path
import runpy
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time

fixture = runpy.run_path(str(Path(__file__).with_name("smoke-lune.py")))
verify_desktop_files = runpy.run_path(str(Path(__file__).with_name("build-desktop.py")))["verify_desktop_files"]
linux = sys.platform == "linux"
windows = sys.platform == "win32"


class Model(fixture["Model"]):
    run_after_close = False
    waiting = threading.Event()
    proceed = threading.Event()

    def output(self, request):
        self.waiting.set()
        if not self.proceed.wait(30):
            raise RuntimeError("window did not close")
        if self.run_after_close and len(self.requests) == 1:
            return {"type": "function_call", "call_id": "post-close",
                    "name": "command", "arguments": json.dumps({"command": "printf completed >> owned.txt"})}
        return super().output(request)


def wait(process, predicate, why, timeout=15):
    until = time.monotonic() + timeout
    while time.monotonic() < until:
        if process.poll() is not None:
            raise RuntimeError(f"process exited with {process.returncode} while waiting for {why}")
        value = predicate()
        if value:
            return value
        time.sleep(.08)
    raise RuntimeError(f"timed out waiting for {why}")


def stop(p):
    if p.poll() is None:
        p.terminate()
        try:
            p.wait(5)
        except subprocess.TimeoutExpired:
            p.kill()
            p.wait()


def interact(gui, project, env):
    # This runs exclusively inside the fresh Xvfb started below.
    def window():
        tree = subprocess.check_output(["xwininfo", "-root", "-tree"], env=env, text=True)
        return next((int(line.split()[0], 16) for line in tree.splitlines()
                     if '"Lune"' in line and "1340x860" in line), None)

    wid = wait(gui, window, "the native window")
    x, test = c.CDLL("libX11.so.6"), c.CDLL("libXtst.so.6")
    x.XOpenDisplay.restype = c.c_void_p
    display = c.c_void_p(x.XOpenDisplay(env["DISPLAY"].encode()))
    if not display:
        raise RuntimeError("missing test display")
    x.XSetInputFocus(display, wid, 2, 0)

    def key(value, down):
        test.XTestFakeKeyEvent(display, x.XKeysymToKeycode(display, value), down, 5)

    def send(text):
        for char in text:
            value = 0xff0d if char == "\n" else ord(char)
            key(value, 1)
            key(value, 0)
        x.XSync(display, 0)

    # Give the native controls a frame to mount after the workspace opens.
    time.sleep(.25)
    test.XTestFakeMotionEvent(display, 0, 670, 813, 0)
    for down in (1, 0):
        test.XTestFakeButtonEvent(display, 1, down, 10)
    send("verify native work\n")
    wait(gui, Model.waiting.is_set, "the admitted request")
    key(0xffe3, 1)
    send("`")
    key(0xffe3, 0)
    x.XSync(display, 0)
    time.sleep(.8)
    send("touch shellok\n")
    wait(gui, (project / "shellok").exists, "a live terminal")
    shell_pid = int((project / "shell.pid").read_text().strip())
    # WM_DELETE_WINDOW exercises normal teardown, including terminal cleanup.
    class Close(c.Structure):
        _fields_ = [("kind", c.c_int), ("serial", c.c_ulong), ("sent", c.c_int),
                    ("display", c.c_void_p), ("window", c.c_ulong), ("protocol", c.c_ulong),
                    ("format", c.c_int), ("data", c.c_long * 5), ("pad", c.c_long * 16)]
    x.XInternAtom.restype = c.c_ulong
    ev = Close(33, 0, 1, display, wid, x.XInternAtom(display, b"WM_PROTOCOLS", 0), 32)
    ev.data[0] = x.XInternAtom(display, b"WM_DELETE_WINDOW", 0)
    x.XSendEvent(display, wid, 0, 0, c.byref(ev))
    x.XSync(display, 0)
    x.XCloseDisplay(display)
    if gui.wait(10) != 0:
        raise RuntimeError("desktop did not close cleanly")
    wait_for_exit = time.monotonic() + 5
    while time.monotonic() < wait_for_exit:
        try:
            state = Path(f"/proc/{shell_pid}/stat").read_text().split(") ")[1].split()[0]
        except FileNotFoundError:
            break
        if state == "Z":
            break
        time.sleep(.05)
    else:
        raise RuntimeError("manual shell survived window closure")


def scenario(root, project, env, model, core, exe):
    kwargs = dict(env=env, cwd=project)
    service = subprocess.Popen([core, "__local-service"], **kwargs)
    try:
        endpoint = root / ".lune/local" / ("access" if windows else "service.sock")
        wait(service, endpoint.exists, "the isolated service")
        client = subprocess.Popen([core, "local", project], stdin=subprocess.PIPE,
                                  stdout=subprocess.PIPE, text=True, encoding="utf-8", **kwargs)
        try:
            def call(method, **params):
                request = dict(jsonrpc="2.0", id=1, method=method, params=params)
                client.stdin.write(json.dumps(request) + "\n")
                client.stdin.flush()
                reply = json.loads(client.stdout.readline())
                if "result" not in reply:
                    raise RuntimeError(f"smoke fixture failed at {method}")
                return reply["result"]

            call("runtime.hello", clientName="desktop-smoke", clientVersion="1")
            session = call("session.create", interactive=True)["id"]

            def active():
                data = subprocess.check_output([core, "local-request", "index"], input=b"{}", timeout=8, **kwargs)
                return any(item.get("lastSessionId") == session for item in json.loads(data))

            if active():
                raise RuntimeError("fixture already marked its own session active")
            gui = subprocess.Popen([exe, "--workspace", project], **kwargs)
            try:
                wait(gui, active, "the installed UI selecting a real session")
                if linux:
                    interact(gui, project, env)
                else:
                    # No accessibility permission or keystroke injection on
                    # native runners. Exercise actual widgets in the Go tests.
                    wait(gui, lambda: call("runtime.state", sessionId=session)["task"]["status"] == "idle",
                         "the idle runtime")
            finally:
                stop(gui)
            if linux:
                model.proceed.set()

                def complete():
                    view = call("session.view", sessionId=session)
                    return (view.get("lastResult", {}).get("status") == "completed"
                            and fixture["REPLY"] in json.dumps(view["entries"]))

                wait(service, complete, "the turn completing after window close")
                if len(model.requests) != 1:
                    raise RuntimeError("duplicate provider request")
        finally:
            client.stdin.close()
            stop(client)
    finally:
        model.proceed.set()
        stop(service)


def appimage_scenario(home, project, env, exe):
    # Start with no client or daemon. Only the AppImage may activate the
    # service. No observer can accidentally restart it after unmount.
    local = home / ".lune/local"
    marker = local / "access"
    gui = subprocess.Popen([exe, "--workspace", project], env=env, cwd=project)
    try:
        wait(gui, marker.exists, "automatic service activation")
        generation = marker.stat().st_mtime_ns
        dbpath, = wait(gui, lambda: list((home / ".lune/workspaces").glob("*/*.db")), "workspace initialization")
        time.sleep(.6)
        interact(gui, project, env)
        if exe.name == "AppRun":
            exe.parent.rename(home / "unmounted")
        Model.proceed.set()
        deadline = time.monotonic() + 25
        while len(Model.requests) < 2 and time.monotonic() < deadline:
            time.sleep(.1)
        result = project / "owned.txt"
        if len(Model.requests) != 2 or not result.exists() or result.read_text() != "completed":
            raise RuntimeError("the service did not start a new command after unmount")
        if marker.stat().st_mtime_ns != generation:
            raise RuntimeError("unexpected daemon restart")
    finally:
        Model.proceed.set()
        stop(gui)
        deadline = time.monotonic() + 90
        while marker.exists() and time.monotonic() < deadline:
            time.sleep(.5)
        if marker.exists():
            raise RuntimeError("idle service did not exit")
    # Inspect the disposable workspace only after its sole service has exited.
    with closing(sqlite3.connect(dbpath.as_uri() + "?mode=ro", uri=True)) as db:
        results = db.execute("SELECT status, response FROM turn_results").fetchall()
    if len(results) != 1 or results[0][0] != "completed" or fixture["REPLY"].encode() not in (results[0][1] or b""):
        raise RuntimeError("expected one durable completion after unmount")
    if len(Model.requests) != 2 or result.read_text() != "completed":
        raise RuntimeError("work was duplicated after unmount")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("package", type=Path, help="Directory containing the platform package")
    parser.add_argument("--mount", action="store_true", help="Launch the AppImage with FUSE instead of extraction")
    opts = parser.parse_args()
    out = opts.package.resolve()
    if linux and os.environ.get("LUNE_SMOKE_DISPLAY") != "private":
        subprocess.run(["xvfb-run", "-a", "-s", "-screen 0 1440x960x24 -nolisten tcp",
                        sys.executable, *sys.argv], env=dict(os.environ, LUNE_SMOKE_DISPLAY="private"), check=True)
        return
    with tempfile.TemporaryDirectory(dir=None if windows else "/tmp", prefix="ln-") as tmp:
        root = Path(tmp)
        keep = ("PATH", "SystemRoot", "ComSpec", "PATHEXT", "DISPLAY", "XAUTHORITY", "LD_LIBRARY_PATH",
                "WINDIR", "ProgramFiles", "ProgramFiles(x86)", "SystemDrive", "TMP", "TEMP")
        env = {k: os.environ[k] for k in keep if k in os.environ}
        env.update(LANG="C.UTF-8", MYGO_LOCALE="en", MYGO_GPU="0")
        if linux:
            shell = root / "fixture-shell"
            shell.write_text('#!/bin/sh\necho "$$" > shell.pid\nexec /bin/sh\n')
            shell.chmod(0o700)
            env.update(GDK_BACKEND="x11", GTK_A11Y="none", SHELL=str(shell))
            image, = out.glob("*.AppImage")
            deb, = out.glob("*.deb")
            subprocess.run(["dpkg-deb", "-x", deb, root / "deb"], check=True)
            extracted = root / "deb/opt/lune-desktop"
            core = extracted / "bin/lune-core"
            packages = [extracted / "lune-desktop", image]
        elif windows:
            installer, = out.glob("*-setup-*.exe")
            app = root / "unpacked"
            subprocess.run(["7z", "x", "-y", installer, "-o" + str(app)], check=True, stdout=subprocess.DEVNULL)
            exe, = app.rglob("Lune.exe")
            core, packages = exe.parent / "bin/lune-core.exe", [exe]
        else:
            app = out / "Lune.app"
            subprocess.run(["codesign", "--verify", "--deep", "--strict", app], check=True)
            dmg, = out.glob("*.dmg")
            subprocess.run(["hdiutil", "verify", dmg], check=True)
            core, packages = app / "Contents/Resources/bin/lune-core", [app / "Contents/MacOS/Lune"]
        verify_desktop_files(core.parent.parent)
        for num, path in enumerate(packages):
            home = root / str(num)
            project = home / "Smoke workspace"
            project.mkdir(parents=True)
            config_dir = home / ".lune"
            config_dir.mkdir(mode=0o700)
            for name in ("HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"):
                env[name] = str(home)
            print(f"Checking {path.name}", flush=True)
            if path.suffix == ".AppImage" and not opts.mount:
                env.update(APPIMAGE=str(path), APPDIR=str(root / "squashfs-root"))
                subprocess.run([path, "--appimage-extract"], cwd=root, env=env, check=True, stdout=subprocess.DEVNULL)
                verify_desktop_files(root / "squashfs-root")
                path = root / "squashfs-root/AppRun"
            Model.run_after_close = linux and num == 1
            Model.requests = []
            Model.waiting.clear()
            Model.proceed.clear()
            with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Model) as server:
                model = {"providers": {"mock": {"protocol": "responses", "baseURL": f"http://127.0.0.1:{server.server_port}"}},
                         "profiles": {"mock": {"provider": "mock", "model": "fixture"}}, "defaultProfile": "mock"}
                (config_dir / "config.json").write_text(json.dumps(dict(models=model)), encoding="utf-8")
                worker = threading.Thread(target=server.serve_forever, daemon=True)
                worker.start()
                try:
                    if Model.run_after_close:
                        appimage_scenario(home, project, env, path)
                    else:
                        scenario(home, project, env, Model, core, path)
                finally:
                    server.shutdown()
                    worker.join()
            if linux and num:
                caches = list((home / ".lune/native/helpers").glob("*/lune-core"))
                if len(caches) != 1 or caches[0].read_bytes() != core.read_bytes():
                    raise RuntimeError("AppImage did not retain a matching service")
        print("Native package smoke passed")


if __name__ == "__main__":
    main()
