"""Run a Windows UI test on a temporary desktop without switching the display."""

import ctypes as c
from ctypes import wintypes as w
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import uuid


class StartupInfo(c.Structure):
    _fields_ = [
        ("cb", w.DWORD), ("reserved", w.LPWSTR), ("desktop", w.LPWSTR), ("title", w.LPWSTR),
        ("geometry", w.DWORD * 7), ("show", w.WORD), ("size", w.WORD), ("data", c.c_void_p),
        ("stdin", w.HANDLE), ("stdout", w.HANDLE), ("stderr", w.HANDLE),
    ]


class ProcessInfo(c.Structure):
    _fields_ = [("process", w.HANDLE), ("thread", w.HANDLE), ("pid", w.DWORD), ("tid", w.DWORD)]


def isolated():
    """Re-enter the same script on a private desktop. Fail closed if unavailable."""
    user = c.WinDLL("user32", use_last_error=True)
    kernel = c.WinDLL("kernel32", use_last_error=True)
    prefix = "LuneTrial-"
    if "LUNE_TEST_DESKTOP" in os.environ:
        expected = os.environ.pop("LUNE_TEST_DESKTOP")
        current = c.create_unicode_buffer(256)
        size = w.DWORD()
        user.GetThreadDesktop.restype = w.HANDLE
        desktop = w.HANDLE(user.GetThreadDesktop(kernel.GetCurrentThreadId()))
        if (not expected.startswith(prefix) or
                not user.GetUserObjectInformationW(desktop, 2, current, c.sizeof(current), c.byref(size))
                or current.value != expected):
            raise RuntimeError("refusing to run outside the temporary desktop")
        sys.stderr = sys.stdout = open(os.environ.pop("LUNE_TEST_OUTPUT"), "x", encoding="utf-8", buffering=1)
        # An interrupted launcher must not leave another batch of windows
        # running. Interrupt Python so each fixture's finally block runs.
        kernel.OpenProcess.restype = w.HANDLE
        parent = w.HANDLE(kernel.OpenProcess(0x00100000, False, os.getppid()))  # SYNCHRONIZE
        if not parent:
            raise c.WinError(c.get_last_error())

        def watch_launcher():
            import _thread
            kernel.WaitForSingleObject(parent, 0xffffffff)
            kernel.CloseHandle(parent)
            _thread.interrupt_main()

        threading.Thread(target=watch_launcher, daemon=True).start()
        return

    name = prefix + uuid.uuid4().hex
    user.CreateDesktopW.restype = w.HANDLE
    # DESKTOP_CREATEWINDOW, READOBJECTS and WRITEOBJECTS. Never switch desktops.
    desktop = w.HANDLE(user.CreateDesktopW(name, None, None, 0, 0x83, None))
    if not desktop:
        raise c.WinError(c.get_last_error())
    try:
        with tempfile.TemporaryDirectory(prefix="lune-ui-") as tmp:
            log = Path(tmp) / "result.txt"
            env = dict(os.environ, LUNE_TEST_DESKTOP=name, LUNE_TEST_OUTPUT=str(log))
            block = c.create_unicode_buffer("".join(f"{k}={v}\0" for k, v in sorted(env.items())))
            command = c.create_unicode_buffer(subprocess.list2cmdline([sys.executable, "-B", "-X", "utf8", *sys.argv]))
            info, proc = StartupInfo(), ProcessInfo()
            info.cb, info.desktop = c.sizeof(info), name
            flags = subprocess.CREATE_NO_WINDOW | 0x400  # CREATE_UNICODE_ENVIRONMENT
            if not kernel.CreateProcessW(sys.executable, command, None, None, False, flags, block,
                                         None, c.byref(info), c.byref(proc)):
                raise c.WinError(c.get_last_error())
            kernel.CloseHandle(w.HANDLE(proc.thread))
            handle = w.HANDLE(proc.process)
            try:
                while (result := kernel.WaitForSingleObject(handle, 250)) == 258:
                    pass
                if result:
                    raise c.WinError(c.get_last_error())
                code = w.DWORD()
                if not kernel.GetExitCodeProcess(handle, c.byref(code)):
                    raise c.WinError(c.get_last_error())
            finally:
                kernel.CloseHandle(handle)
            if not log.exists():
                raise RuntimeError("private desktop failed to initialize")
            print(log.read_text(encoding="utf-8"), end="", flush=True)
            raise SystemExit(code.value)
    finally:
        user.CloseDesktop(desktop)
