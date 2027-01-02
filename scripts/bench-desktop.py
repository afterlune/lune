"""Measure the Windows package in isolated profiles, then reopen each draft.
Ready means a visible MyGo surface and an existing workspace database.
Tests run on a private desktop by default. Each trial opens two windows per
package. Use --baseline to interleave both packages on the same machine.
input_frame_ms records the first frame after typing into the ready composer.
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
import threading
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


MILESTONES = {"main", "private_store", "local_host", "mygo_ready", "first_frame",
              "workspace", "composer_ready", "input_frame"}


# Earlier reference packages report only the original milestones.
STAGES = {"private_start", "host_start", "storage_wait", "storage_ready",
          "prepared", "window_start", "window_created"}
RENDER_STAGES = {"view_start", "view_built", "input_changed"}


def read_timings(pipe, start_us, events):
    known = MILESTONES | STAGES | RENDER_STAGES
    # Never retain application output or the content of a draft.
    with pipe:
        for line in pipe:
            parts = line.decode("ascii", errors="ignore").split()
            if len(parts) != 3 or parts[0] != "lune-startup" or parts[1] not in known:
                continue
            if parts[2].isdigit():
                events.setdefault(parts[1], round((int(parts[2]) - start_us) / 1000, 1))


def trial(folder, home, fresh, instrumented):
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
    env.update(MYGO_GPU="0", MYGO_LOCALE="en", LUNE_DESKTOP_TIMINGS="1")
    events = {}
    start_us = time.time_ns() // 1000
    start = time.perf_counter()
    proc = subprocess.Popen([folder / "Lune.exe", "--workspace", work], cwd=work, env=env,
                            stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
    reader = threading.Thread(target=read_timings, args=(proc.stdout, start_us, events), daemon=True)
    reader.start()
    try:
        observed = {}

        def ready_window():
            if "surface" not in observed:
                handles = window(proc.pid)
                if handles:
                    observed["surface"] = handles
                    observed["window_ms"] = round((time.perf_counter() - start) * 1000, 1)
            if "database_ms" not in observed and any(config.glob("workspaces/*/lune-v8.db")):
                observed["database_ms"] = round((time.perf_counter() - start) * 1000, 1)
            return "database_ms" in observed and observed.get("surface")

        hwnd, surface = until(proc, ready_window)
        ready = (time.perf_counter() - start) * 1000
        del observed["surface"]
        instrumented = instrumented or "main" in events
        if instrumented:
            until(proc, lambda: "composer_ready" in events)
        else:
            time.sleep(1)
        if fresh or instrumented:
            from ctypes.wintypes import RECT
            bounds = RECT()
            if not user.GetClientRect(surface, ctypes.byref(bounds)):
                raise RuntimeError("no client bounds")
            pos = (bounds.right * 3 // 5) | (bounds.bottom * 52 // 100 << 16)
            for msg, key in [(0x200, 0), (0x201, 1), (0x202, 0)]:
                if not user.PostMessageW(surface, msg, key, pos):
                    raise RuntimeError("cannot focus the isolated composer")
            posted = (time.time_ns() // 1000 - start_us) / 1000
            for char in marker:
                if not user.PostMessageW(surface, 0x102, ord(char), 1):
                    raise RuntimeError("cannot type into the isolated composer")
            if instrumented:
                until(proc, lambda: "input_frame" in events)
                latency = round(events["input_frame"] - posted, 1)
                if latency < 0:
                    raise RuntimeError("input frame reported before typing")
                observed["input_latency_ms"] = latency
        time.sleep(1)
        rss, handles, count = sample(proc)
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
        reader.join(timeout=2)
        if instrumented:
            if not MILESTONES <= events.keys() or not 0 <= events["composer_ready"] <= events["input_frame"]:
                raise RuntimeError("incomplete or out-of-order startup measurements")
            observed.update({event + "_ms": events[event] for event in sorted(events)})
            if STAGES.intersection(events):
                observed.update(stage_durations(events))
            if RENDER_STAGES.intersection(events):
                observed.update(render_durations(events, posted))
        return {**observed, "ready_ms": round(ready, 1), "rss_mib": rss, "handles": handles,
                "active_rss_mib": active, "active_handles": active_handles, "hidden_rss_mib": hidden,
                "hidden_handles": hidden_handles, "processes": max(count, children, minimized),
                "exit_ms": round(exit_ms, 1)}
    finally:
        if proc.poll() is None:
            proc.terminate()
            proc.wait(timeout=10)


def render_durations(events, posted):
    if not RENDER_STAGES <= events.keys():
        raise RuntimeError("incomplete render stages")
    # The first change is the composer's OnChange, not the OS keyboard event.
    if not (events["view_start"] <= events["view_built"] <= events["first_frame"]
            <= posted <= events["input_changed"] <= events["input_frame"]):
        raise RuntimeError("out-of-order render stages")
    return {
        "view_build_ms": round(events["view_built"] - events["view_start"], 1),
        "first_frame_after_build_ms": round(events["first_frame"] - events["view_built"], 1),
        "post_to_change_ms": round(events["input_changed"] - posted, 1),
        "change_to_frame_ms": round(events["input_frame"] - events["input_changed"], 1),
    }


def stage_durations(events):
    if not STAGES <= events.keys():
        raise RuntimeError("incomplete startup stages")
    durations = {}
    for name, start, finish in (
        ("private_open", "private_start", "private_store"),
        ("host_open", "host_start", "local_host"),
        ("storage_block", "storage_wait", "storage_ready"),
        ("prepare", "storage_ready", "prepared"),
        ("native_create", "window_start", "window_created"),
        ("workspace_to_input", "workspace", "composer_ready"),
    ):
        elapsed = round(events[finish] - events[start], 1)
        if elapsed < 0:
            raise RuntimeError("out-of-order startup stages")
        durations[name + "_ms"] = elapsed
    return durations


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
    if args.out and args.out.exists():
        parser.error("choose a new report path")
    if not args.visible:
        from desktop_fixture import isolated
        isolated()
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
                    trials.append(trial(path, home, phase == "fresh", name == "candidate"))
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
        env = dict(os.environ, GOWORK="off", GOMAXPROCS="1", GOFLAGS="-p=1", LUNE_TEST_BIN=str(folder / "bin"),
                   MYGO_GHOSTTY_VT=str(folder / "ghostty-vt.dll"), LUNE_DESKTOP_STRESS="1",
                   LUNE_DESKTOP_SOAK=args.soak)
        # Match the packaged renderer. The inspector's Tester retains a
        # cumulative log of every rebuild, distorting live heap samples.
        subprocess.run(["go", "test", "-tags=mygo_nowebview,mygo_noinspector,mygo_nodownload",
                        "-timeout=0", "-count=1", "-v", "-run",
                        "TestDesktopStress|TestDesktopLargeWorkspace|TestDesktopInteractionLatency|TestConversationVirtualizes",
                        "./internal/workbench"], cwd=Path(__file__).resolve().parents[1] / "desktop",
                       env=env, check=True)
    fresh = summary["candidate"]["fresh"]["median"]
    if fresh["ready_ms"] > 350 or fresh["rss_mib"] > 90 or any(
            t["processes"] != 1 for rows in measurements["candidate"].values() for t in rows):
        raise SystemExit("desktop startup budget exceeded")


if __name__ == "__main__":
    main()
