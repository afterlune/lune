"""Measure packaged Windows startup with an empty profile per trial."""

import argparse
import ctypes
import json
import os
from pathlib import Path
from statistics import median
import subprocess
import tempfile
import time


def window(pid):
    user = ctypes.windll.user32
    handles = []

    @ctypes.WINFUNCTYPE(ctypes.c_int, ctypes.c_void_p, ctypes.c_void_p)
    def visit(handle, _):
        owner = ctypes.c_ulong()
        hwnd = ctypes.c_void_p(handle)
        user.GetWindowThreadProcessId(hwnd, ctypes.byref(owner))
        if owner.value == pid and user.IsWindowVisible(hwnd):
            handles.append(hwnd)
        return 1

    user.EnumWindows(visit, 0)
    return handles[0] if handles else None


def trial(folder, home):
    work = home / "workspace"
    work.mkdir(parents=True)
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
    env = {k: os.environ[k] for k in ("PATH", "SYSTEMROOT", "COMSPEC", "PATHEXT", "WINDIR",
                                      "PROGRAMFILES", "SYSTEMDRIVE", "TMP", "TEMP") if k in os.environ}
    for key in ("HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"):
        env[key] = str(home)
    env["MYGO_GPU"] = "0"
    start = time.perf_counter()
    proc = subprocess.Popen([folder / "Lune.exe", "--workspace", work], cwd=work, env=env,
                            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    try:
        while time.perf_counter() - start < 12:
            if proc.poll() is not None:
                raise RuntimeError("desktop exited before startup")
            hwnd = window(proc.pid)
            if hwnd and any(config.glob("workspaces/*/lune-v8.db")):
                break
            time.sleep(.005)
        else:
            raise TimeoutError("no visible window and workspace database")
        ready = (time.perf_counter() - start) * 1000
        time.sleep(1)
        measure = f"""
        $ErrorActionPreference = 'Stop'
        $rss = (Get-Process -Id {proc.pid}).WorkingSet64
        $children = @(Get-CimInstance Win32_Process -Filter 'ParentProcessId = {proc.pid}')
        Write-Output $rss (1 + $children.Count)
        """
        output = subprocess.check_output(["powershell.exe", "-NoProfile", "-NonInteractive", "-Command", measure],
                                         creationflags=subprocess.CREATE_NO_WINDOW, timeout=15)
        rss, count = map(int, output.split())
        if not ctypes.windll.user32.PostMessageW(hwnd, 0x10, 0, 0) or proc.wait(timeout=15):
            raise RuntimeError("desktop did not close normally")
        return {"ready_ms": round(ready, 1), "rss_mib": round(rss / 1048576, 2), "processes": count}
    finally:
        if proc.poll() is None:
            proc.terminate()
            proc.wait(timeout=10)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("folder", type=Path, help="packaged windows-amd64 directory")
    parser.add_argument("--trials", type=int, default=5)
    parser.add_argument("--stress", action="store_true", help="also create a temporary 100,000-file workspace")
    parser.add_argument("--soak", default="90s", help="minimum duration of stress session switching")
    args = parser.parse_args()
    if os.name != "nt" or args.trials < 1:
        parser.error("requires Windows and at least one trial")
    folder = args.folder.resolve()
    with tempfile.TemporaryDirectory(prefix="lune-bench-") as tmp:
        trials = [trial(folder, Path(tmp) / str(i)) for i in range(args.trials)]
    medians = {k: median(t[k] for t in trials) for k in trials[0]}
    print(json.dumps({"trials": trials, "median": medians}), flush=True)
    if args.stress:
        env = dict(os.environ, GOWORK="off", LUNE_TEST_BIN=str(folder / "bin"),
                   MYGO_GHOSTTY_VT=str(folder / "ghostty-vt.dll"), LUNE_DESKTOP_STRESS="1",
                   LUNE_DESKTOP_SOAK=args.soak)
        subprocess.run(["go", "test", "-tags=mygo_nowebview", "-timeout=0", "-count=1", "-v", "-run",
                        "TestDesktopStress|TestDesktopLargeWorkspace|TestConversationVirtualizes",
                        "./internal/workbench"], cwd=Path(__file__).resolve().parents[1] / "desktop",
                       env=env, check=True)
    if medians["ready_ms"] > 350 or medians["rss_mib"] > 90 or any(t["processes"] != 1 for t in trials):
        raise SystemExit("desktop startup budget exceeded")


if __name__ == "__main__":
    main()
