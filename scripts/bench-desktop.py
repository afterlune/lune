"""Measure the Windows package in isolated profiles, then reopen each draft.
Ready means a visible MyGo surface and an existing workspace database.
Each trial opens, minimizes, restores and closes two visible windows per
package. Use --baseline to interleave both packages on the same machine.
"""

import argparse
from contextlib import closing
import ctypes
import hashlib
import json
import math
import os
from pathlib import Path
import sqlite3
from statistics import median
import subprocess
import tempfile
import time


def window(pid):
    user = ctypes.windll.user32
    handles = []
    user.FindWindowExW.restype = ctypes.c_void_p

    @ctypes.WINFUNCTYPE(ctypes.c_int, ctypes.c_void_p, ctypes.c_void_p)
    def visit(handle, _):
        owner = ctypes.c_ulong()
        hwnd = ctypes.c_void_p(handle)
        user.GetWindowThreadProcessId(hwnd, ctypes.byref(owner))
        if owner.value == pid and user.IsWindowVisible(hwnd):
            child = user.FindWindowExW(hwnd, None, "MyGoSurface", None)
            if child:
                handles.append((hwnd, ctypes.c_void_p(child)))
        return 1

    user.EnumWindows(visit, 0)
    return handles[0] if handles else None


def until(proc, predicate):
    limit = time.monotonic() + 12
    while time.monotonic() < limit:
        if proc.poll() is not None:
            raise RuntimeError("desktop exited before the measurement")
        value = predicate()
        if value:
            return value
        time.sleep(.005)
    raise TimeoutError("desktop did not reach the expected state")


def prepare(home):
    (home / "workspace").mkdir(parents=True)
    config = home / ".lune"
    native = config / "native"
    native.mkdir(parents=True)
    (native / "preferences.json").write_text(json.dumps({"MuteNotifications": True, "Shortcut": ""}))
    models = {
        "providers": {"fixture": {"baseURL": "http://127.0.0.1:1", "protocol": "responses"}},
        "profiles": {"test": {"model": "fixture", "provider": "fixture"}},
        "defaultProfile": "test",
    }
    (config / "config.json").write_text(json.dumps({"models": models}))


def sample(proc):
    measure = f"""
    $ErrorActionPreference = 'Stop'
    $task = Get-Process -Id {proc.pid}
    $children = @(Get-CimInstance Win32_Process -Filter 'ParentProcessId = {proc.pid}')
    Write-Output $task.WorkingSet64 $task.HandleCount (1 + $children.Count)
    """
    data = subprocess.check_output(["powershell.exe", "-NoProfile", "-NonInteractive", "-Command", measure],
                                   creationflags=subprocess.CREATE_NO_WINDOW, timeout=15)
    rss, handles, count = map(int, data.split())
    return round(rss / 1048576, 2), handles, count


def trial(folder, home, fresh):
    user = ctypes.windll.user32
    work = home / "workspace"
    config = home / ".lune"
    db = config / "native/desktop.db"
    marker = "offline input fixture"
    env = {k: os.environ[k] for k in ("SYSTEMROOT", "COMSPEC", "PATHEXT", "WINDIR",
                                      "PROGRAMFILES", "SYSTEMDRIVE", "TMP", "TEMP") if k in os.environ}
    env["PATH"] = str(Path(env["SYSTEMROOT"]) / "System32")
    for key in ("HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"):
        env[key] = str(home)
    env.update(MYGO_GPU="0", MYGO_LOCALE="en")
    start = time.perf_counter()
    proc = subprocess.Popen([folder / "Lune.exe", "--workspace", work], cwd=work, env=env,
                            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    try:
        hwnd, surface = until(proc, lambda: any(config.glob("workspaces/*/lune-v8.db")) and window(proc.pid))
        ready = (time.perf_counter() - start) * 1000
        time.sleep(1)
        rss, handles, count = sample(proc)
        if fresh:
            from ctypes.wintypes import RECT
            bounds = RECT()
            if not user.GetClientRect(surface, ctypes.byref(bounds)):
                raise RuntimeError("no client bounds")
            pos = (bounds.right * 3 // 5) | (bounds.bottom * 52 // 100 << 16)
            for msg, key in [(0x200, 0), (0x201, 1), (0x202, 0)]:
                if not user.PostMessageW(surface, msg, key, pos):
                    raise RuntimeError("cannot focus the isolated composer")
            time.sleep(.15)
            for char in marker:
                if not user.PostMessageW(surface, 0x102, ord(char), 1):
                    raise RuntimeError("cannot type into the isolated composer")
            time.sleep(.6)
        active, active_handles, children = sample(proc)
        if not user.PostMessageW(hwnd, 0x112, 0xF020, 0):
            raise RuntimeError("cannot minimize the isolated window")
        until(proc, lambda: user.IsIconic(hwnd))
        time.sleep(.5)
        hidden, hidden_handles, minimized = sample(proc)
        if not user.PostMessageW(hwnd, 0x112, 0xF120, 0):
            raise RuntimeError("cannot restore the isolated window")
        until(proc, lambda: not user.IsIconic(hwnd))
        time.sleep(.2)
        close_start = time.perf_counter()
        if not user.PostMessageW(hwnd, 0x10, 0, 0) or proc.wait(timeout=15):
            raise RuntimeError("desktop did not close normally")
        exit_ms = (time.perf_counter() - close_start) * 1000
        if not db.is_file() or marker.encode() in db.read_bytes():
            raise RuntimeError("private database missing or unencrypted draft")
        with closing(sqlite3.connect(db.as_uri() + "?mode=ro", uri=True)) as store:
            if store.execute("SELECT count(*) FROM items WHERE bucket='draft'").fetchone()[0] != 1:
                raise RuntimeError("expected one saved draft in the fixture")
        return {"ready_ms": round(ready, 1), "rss_mib": rss, "handles": handles,
                "active_rss_mib": active, "active_handles": active_handles, "hidden_rss_mib": hidden,
                "hidden_handles": hidden_handles, "processes": max(count, children, minimized),
                "exit_ms": round(exit_ms, 1)}
    finally:
        if proc.poll() is None:
            proc.terminate()
            proc.wait(timeout=10)


def distribution(trials):
    keys = trials[0].keys()
    return {"trials": trials, "median": {k: median(t[k] for t in trials) for k in keys},
            "p95": {k: sorted(t[k] for t in trials)[math.ceil(len(trials) * .95) - 1] for k in keys}}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("folder", type=Path, help="packaged windows-amd64 directory")
    parser.add_argument("--baseline", type=Path, help="reference package on the same machine")
    parser.add_argument("--out", type=Path, help="new JSON file for measurements")
    parser.add_argument("--trials", type=int, default=5)
    parser.add_argument("--visible", action="store_true", help="run on the active Windows desktop")
    parser.add_argument("--stress", action="store_true", help="also create a temporary 100,000-file workspace")
    parser.add_argument("--soak", default="90s", help="minimum duration of stress session switching")
    args = parser.parse_args()
    if os.name != "nt" or args.trials < 1:
        parser.error("requires Windows and at least one trial")
    if not args.visible:
        launches = args.trials * 2 * (2 if args.baseline else 1)
        parser.error(f"this benchmark opens {launches} visible windows in sequence. "
                     "Use --visible on an idle desktop to run it.")
    if args.out and args.out.exists():
        parser.error("choose a new report path")
    ctypes.windll.user32.SetProcessDPIAware()
    folder = args.folder.resolve()
    packages = {"candidate": folder}
    if args.baseline:
        packages["baseline"] = args.baseline.resolve()
    measurements = {name: {"fresh": [], "restore": []} for name in packages}
    with tempfile.TemporaryDirectory(prefix="lune-bench-") as tmp:
        for i in range(args.trials):
            order = list(packages.items())
            for name, path in (reversed(order) if i % 2 else order):
                home = Path(tmp) / name / str(i)
                prepare(home)
                for phase, trials in measurements[name].items():
                    trials.append(trial(path, home, phase == "fresh"))
    summary = {}
    for name, runs in measurements.items():
        with (packages[name] / "Lune.exe").open("rb") as f:
            digest = hashlib.file_digest(f, "sha256").hexdigest()
        summary[name] = {"sha256": digest, **{phase: distribution(samples) for phase, samples in runs.items()}}
    if args.out:
        with args.out.open("x", encoding="utf-8") as f:
            json.dump(summary, f, indent=2)
    print(json.dumps(summary), flush=True)
    if args.stress:
        env = dict(os.environ, GOWORK="off", LUNE_TEST_BIN=str(folder / "bin"),
                   MYGO_GHOSTTY_VT=str(folder / "ghostty-vt.dll"), LUNE_DESKTOP_STRESS="1",
                   LUNE_DESKTOP_SOAK=args.soak)
        subprocess.run(["go", "test", "-tags=mygo_nowebview", "-timeout=0", "-count=1", "-v", "-run",
                        "TestDesktopStress|TestDesktopLargeWorkspace|TestDesktopInteractionLatency|TestConversationVirtualizes",
                        "./internal/workbench"], cwd=Path(__file__).resolve().parents[1] / "desktop",
                       env=env, check=True)
    fresh = summary["candidate"]["fresh"]["median"]
    if fresh["ready_ms"] > 350 or fresh["rss_mib"] > 90 or any(
            t["processes"] != 1 for rows in measurements["candidate"].values() for t in rows):
        raise SystemExit("desktop startup budget exceeded")


if __name__ == "__main__":
    main()
