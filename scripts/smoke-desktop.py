#!/usr/bin/env python3
"""Start a packaged Lune window with a disposable, embedded runtime."""

import argparse
from contextlib import closing
import ctypes as c
import filecmp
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
builder = runpy.run_path(str(Path(__file__).with_name("build-desktop.py")))
verify_desktop_files = builder["verify_desktop_files"]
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
                    "name": "command", "arguments": json.dumps({"command": "printf completed >> owned.txt", "yield_time_ms": 5000})}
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
                     if '"Lune"' in line and "1440x960" in line), None)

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

    # Empty and resumed sessions lay out the composer at different heights.
    time.sleep(.25)
    key(0xffe3, 1)
    key(0xffe1, 1)
    send("m")
    key(0xffe1, 0)
    key(0xffe3, 0)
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


def check_linux_helpers(package):
    for name in builder["HELPER_NAMES"]:
        helper = package / "bin" / name
        if helper.is_symlink() or not helper.is_file() or not os.access(helper, os.X_OK):
            raise RuntimeError(f"Packaged helper is not executable: {helper}")


def scenario(home, project, env, exe):
    gui = subprocess.Popen([exe, "--workspace", project], env=env, cwd=project)
    try:
        dbfile, = wait(gui, lambda: list((home / ".lune/workspaces").glob("*/lune-v8.db")), "embedded workspace")
        if (home / ".lune/local").exists():
            raise RuntimeError("unexpected local service")
        if linux:
            interact(gui, project, env)
            if gui.poll() is not None:
                raise RuntimeError("process abandoned an accepted turn")
            if exe.name == "AppRun":
                exe.parent.rename(home / "unmounted")
            Model.proceed.set()
            if gui.wait(35) != 0:
                raise RuntimeError("embedded runtime failed to finish")
            with closing(sqlite3.connect(dbfile.as_uri() + "?mode=ro", uri=True)) as db:
                rows = db.execute("SELECT status,response FROM turn_results").fetchall()
            if len(rows) != 1 or rows[0][0] != "completed" or fixture["REPLY"].encode() not in (rows[0][1] or b""):
                raise RuntimeError("expected one durable completion after close")
            if len(Model.requests) != (2 if Model.run_after_close else 1):
                raise RuntimeError("unexpected number of model requests")
            if Model.run_after_close and (project / "owned.txt").read_text() != "completed":
                raise RuntimeError("missing post-close command result")
        elif windows:
            # Target only the disposable process, never another Lune window.
            user = c.windll.user32
            user.FindWindowExW.restype = c.c_void_p

            def window(exclude=None):
                found = []
                @c.WINFUNCTYPE(c.c_int, c.c_void_p, c.c_void_p)
                def visit(hwnd, _):
                    pid = c.c_ulong()
                    user.GetWindowThreadProcessId(c.c_void_p(hwnd), c.byref(pid))
                    if (pid.value == gui.pid and hwnd != exclude and user.IsWindowVisible(c.c_void_p(hwnd))
                            and user.FindWindowExW(c.c_void_p(hwnd), None, "MyGoSurface", None)):
                        found.append(hwnd)
                    return 1
                user.EnumWindows(visit, 0)
                return found[0] if found else None
            hwnd = wait(gui, window, "desktop window")
            time.sleep(.6)
            frame = c.c_void_p(hwnd)
            target = c.c_void_p(wait(gui, lambda: user.FindWindowExW(frame, None, "MyGoSurface", None), "the MyGo surface"))
            class Rect(c.Structure):
                _fields_ = [(name, c.c_long) for name in ("left", "top", "right", "bottom")]
            rect = Rect()
            if not user.GetClientRect(target, c.byref(rect)):
                raise RuntimeError("missing client bounds")
            pos = (rect.right * 3 // 5) | ((rect.bottom // 2) << 16)

            def post(msg, code=0, arg=0):
                if not user.PostMessageW(target, msg, code, arg):
                    raise RuntimeError("fixture window closed unexpectedly")

            post(0x201, 1, pos)
            post(0x202, 0, pos)
            time.sleep(.15)
            for char in 'verify embedded task':
                post(0x102, ord(char), 1)
            time.sleep(.15)
            post(0x100, 13, 0x1c0001)
            post(0x101, 13, 0xc01c0001)
            wait(gui, Model.waiting.is_set, "a submitted turn")

            def shortcut(surface, vk, scan):
                for message, flags in [(0x100, 0), (0x101, 0xc0000000)]:
                    if not user.PostMessageW(surface, message, vk, flags | (scan << 16) | 1):
                        raise RuntimeError("panel shortcut delivery failed")

            shortcut(target, 0x74, 0x3f)  # F5 opens Git.
            for i in range(2):
                shortcut(target, 0x75, 0x40)  # F6 detaches or docks the panel.
                panel = c.c_void_p(wait(gui, lambda: window(hwnd), "a detached panel"))
                if i == 0:
                    child = c.c_void_p(user.FindWindowExW(panel, None, "MyGoSurface", None))
                    shortcut(child, 0x75, 0x40)
                    wait(gui, lambda: not user.IsWindow(panel), "panel docking")
            user.PostMessageW(frame, 0x0010, 0, 0)
            wait(gui, lambda: not user.IsWindow(frame) and not user.IsWindow(panel), "both windows to close")
            if (home / ".lune/local").exists():
                raise RuntimeError("unexpected local service")
            Model.proceed.set()
            if gui.wait(20) != 0 or len(Model.requests) != 1:
                raise RuntimeError("expected one successful turn after close")
            with closing(sqlite3.connect(dbfile.as_uri() + "?mode=ro", uri=True)) as db:
                records = db.execute("SELECT status FROM turn_results").fetchall()
            if records != [("completed",)]:
                raise RuntimeError("no durable completion after closing the desktop")
        else:
            time.sleep(1)
            if gui.poll() is not None:
                raise RuntimeError("unexpected desktop exit")
    finally:
        Model.proceed.set()
        stop(gui)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("package", type=Path, help="Directory containing the platform package")
    parser.add_argument("--mount", action="store_true", help="Launch the AppImage with FUSE instead of extraction")
    opts = parser.parse_args()
    out = opts.package.resolve()
    if windows:
        from desktop_fixture import isolated
        isolated()
    if linux and os.environ.get("LUNE_SMOKE_DISPLAY") != "private":
        subprocess.run(["xvfb-run", "-a", "-s", "-screen 0 1600x1100x24 -nolisten tcp",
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
            check_linux_helpers(extracted)
            resources = extracted
            packages = [extracted / "lune-desktop", image]
        elif windows:
            installer, = out.glob("*-setup-*.exe")
            app = root / "unpacked"
            subprocess.run(["7z", "x", "-y", installer, "-o" + str(app)], check=True, stdout=subprocess.DEVNULL)
            exe, = app.rglob("Lune.exe")
            resources, packages = exe.parent, [exe]
        else:
            app = out / "Lune.app"
            subprocess.run(["codesign", "--verify", "--deep", "--strict", app], check=True)
            dmg, = out.glob("*.dmg")
            subprocess.run(["hdiutil", "verify", dmg], check=True)
            resources, packages = app / "Contents/Resources", [app / "Contents/MacOS/Lune"]
        verify_desktop_files(resources)
        if any(resources.rglob("lune-core*")):
            raise RuntimeError("desktop must not bundle a Core executable")
        for num, path in enumerate(packages):
            home = root / str(num)
            project = home / "Smoke workspace"
            project.mkdir(parents=True)
            config_dir = home / ".lune"
            config_dir.mkdir(mode=0o700)
            for name in ("HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"):
                env[name] = str(home)
            if windows:
                native = config_dir / "native"
                native.mkdir()
                shortcuts = {"Git": "F5", "Float or dock panel": "F6"}
                (native / "preferences.json").write_text(json.dumps({
                    "Shortcut": "", "MuteNotifications": True, "Bindings": json.dumps(shortcuts)
                }))
            print(f"Checking {path.name}", flush=True)
            if path.suffix == ".AppImage" and not opts.mount:
                env.update(APPIMAGE=str(path), APPDIR=str(root / "squashfs-root"))
                subprocess.run([path, "--appimage-extract"], cwd=root, env=env, check=True, stdout=subprocess.DEVNULL)
                verify_desktop_files(root / "squashfs-root")
                check_linux_helpers(root / "squashfs-root")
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
                    scenario(home, project, env, path)
                finally:
                    server.shutdown()
                    worker.join()
            if linux and num:
                cache, = (home / ".lune/native/appimages").iterdir()
                check_linux_helpers(cache)
                for name in ["lune-desktop", "libghostty-vt.so", *("bin/" + n for n in builder["HELPER_NAMES"])]:
                    if not filecmp.cmp(cache / name, resources / name, shallow=False):
                        raise RuntimeError(f"AppImage did not retain the packaged {name}")
        print("Native package smoke passed")


if __name__ == "__main__":
    main()
