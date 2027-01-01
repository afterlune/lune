#!/usr/bin/env python3
"""Build the self-drawn desktop with the pinned MyGo CLI and matching service helpers."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
DESKTOP = ROOT / "desktop"
GO = os.environ.get("GO", "go")
TARGETS = ("linux-amd64", "windows-amd64", "darwin-arm64")
VERSION = (ROOT / "app/internal/release/VERSION").read_text().strip()
HELPERS = [
    "./app/extensions/sandbox/cmd/lune-sandbox",
    "./app/cmd/lune-pty",
]
HELPER_NAMES = [Path(p).name for p in HELPERS] + ["engram"]


def go(*args, cwd=DESKTOP, env=None, capture=False):
    result = subprocess.run(
        [GO, *map(str, args)], cwd=cwd, env=env, check=True,
        stdout=subprocess.PIPE if capture else None, text=True, encoding="utf-8",
    )
    return result.stdout


def tool_sources(env):
    # The Go module cache is immutable. Building here uses MyGo's own go.sum,
    # without bringing release-only packages into the desktop's module graph.
    go("mod", "download", env=env)
    mygo = Path(go("list", "-m", "-f", "{{.Dir}}", "github.com/egoist/mygo", env=env, capture=True).strip())
    version = (ROOT / "scripts/engram.version").read_text().strip()
    info = json.loads(go("mod", "download", "-json", "github.com/Gentleman-Programming/engram/v3@" + version,
                         env=env, capture=True))
    return mygo, Path(info["Dir"]), version


def build_resources(stage, target, go_env, mygo, engram, version):
    system, arch = target.split("-")
    suffix = ".exe" if system == "windows" else ""
    dst = stage / "resources" / "bin"
    dst.mkdir(parents=True)
    env = dict(go_env, GOOS=system, GOARCH=arch)
    for package in HELPERS:
        go("build", "-trimpath", "-ldflags=-s -w", "-o", dst / (Path(package).name + suffix),
           package, cwd=ROOT, env=dict(env, GOWORK=str(ROOT / "go.work")))
    go("build", "-trimpath", "-ldflags=-s -w -X main.version=" + version.removeprefix("v"),
       "-o", dst / ("engram" + suffix), "./cmd/engram", cwd=engram, env=env)
    licenses = dst.parent / "licenses"
    licenses.mkdir()
    for source, name in [(ROOT / "LICENSE", "Lune"), (ROOT / "NOTICE", "NOTICE"),
                         (mygo / "LICENSE", "MyGo"), (engram / "LICENSE", "Engram")]:
        shutil.copyfile(source, licenses / (name + ".txt"))


def verify_desktop_files(root):
    # Resource directories are copied into installers. Keep browser runtimes
    # and frontend assets out even if they were produced by a previous build.
    for path in root.rglob("*"):
        name = path.name.lower()
        if (name in {"node_modules", "webdist", "node", "node.exe", "libcef.dll", "chrome_elf.dll"}
                or name.startswith(("electron", "webview2", "msedgewebview2", "libwebkit", "chromium"))
                or path.suffix.lower() in {".asar", ".js", ".mjs", ".cjs", ".html", ".htm", ".css", ".wasm"}):
            raise RuntimeError(f"Unexpected browser asset in desktop: {path.relative_to(root)}")


def verify_executable(path, target, native=False):
    if not path.is_file():
        raise RuntimeError(f"Missing executable {path}")
    info = json.loads(go("version", "-m", "-json", path, capture=True))
    props = {entry["Key"]: entry["Value"] for entry in info["Settings"]}
    if target != f'{props["GOOS"]}-{props["GOARCH"]}' or props["CGO_ENABLED"] != "0":
        raise RuntimeError(f"Unexpected target for {path}")
    if native:
        for dep in info.get("Deps", []):
            if any(word in dep["Path"].lower() for word in ("webview", "webkit", "electron", "chromium")):
                raise RuntimeError(f"Desktop linked a browser module: {dep['Path']}")
        tags = set(props.get("-tags", "").split(","))
        if not {"mygo_nowebview", "mygo_nodownload", "mygo_noinspector"} <= tags:
            raise RuntimeError("Desktop must have no WebView, inspector or runtime downloads")


def inspect(out, target, mygo):
    system, _ = target.split("-")
    suffix = ".exe" if system == "windows" else ""
    if system == "darwin":
        app = out / "Lune.app/Contents"
        exe, assets = app / "MacOS/Lune", app / "Resources"
    else:
        exe = out / ("Lune.exe" if suffix else "lune-desktop")
        assets = out
    if any(out.rglob("lune-core" + suffix)):
        raise RuntimeError("Unexpected standalone Core in desktop package")
    verify_desktop_files(out)
    verify_executable(exe, target, True)
    for name in HELPER_NAMES:
        verify_executable(assets / "bin" / (name + suffix), target)
    manifest = json.loads((mygo / "plugins/terminal/mygo-plugin.json").read_text())
    lib = manifest["libraries"][0]["files"][target]
    matches = list(assets.parent.rglob(lib["name"])) if system == "darwin" else [out / lib["name"]]
    if len(matches) != 1 or not matches[0].is_file():
        raise RuntimeError("Expected one packaged Ghostty terminal library")
    # Signing a Mach-O rewrites its code directory. MyGo checks the download
    # before signing, then the macOS job checks the complete bundle signature.
    if system != "darwin" or sys.platform != "darwin":
        if hashlib.sha256(matches[0].read_bytes()).hexdigest() != lib["sha256"]:
            raise RuntimeError("Unexpected terminal library digest")
    installers = {"linux": ["*.deb", "*.AppImage"], "windows": ["*-setup-*.exe"],
                  "darwin": ["*.dmg"] if sys.platform == "darwin" else []}
    sums = []
    for pattern in installers[system]:
        paths = list(out.glob(pattern))
        if len(paths) != 1:
            raise RuntimeError(f"Expected one {pattern} for {target}")
        with paths[0].open("rb") as package:
            digest = hashlib.file_digest(package, "sha256").hexdigest()
        sums.append(f"{digest}  {paths[0].name}\n")
    if sums:
        (out / f"SHA256SUMS.{target}").write_text("".join(sums), encoding="utf-8", newline="\n")
    return assets / "bin", matches[0]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("targets", nargs="+", choices=TARGETS)
    parser.add_argument("--output", type=Path, default=ROOT / "bin/desktop")
    parser.add_argument("--test", action="store_true", help="Run integration tests against the native host package")
    args = parser.parse_args()
    # MyGo takes Linux helper modes from the staging filesystem. Windows
    # reports 0644 for extensionless Go binaries, including lune-pty.
    if os.name == "nt" and "linux-amd64" in args.targets:
        parser.error("Build Linux packages on a POSIX filesystem (e.g. inside WSL) to preserve executable permissions.")
    env = dict(os.environ, GOWORK="off", CGO_ENABLED="0")
    for key in ["GOOS", "GOARCH", "GOFLAGS"]:
        env.pop(key, None)
    host = "-".join(go("env", "GOHOSTOS", "GOHOSTARCH", env=env, capture=True).split())
    if args.test and args.targets != [host]:
        parser.error(f"--test requires the native target {host}")
    if json.loads((DESKTOP / "mygo.json").read_text())["linux"].get("webview") is not False:
        parser.error("Desktop must disable the WebView backend")
    verify_desktop_files(DESKTOP / "resources")
    dest = args.output.resolve()
    dest.mkdir(parents=True, exist_ok=True)
    mygo, engram, version = tool_sources(env)
    with tempfile.TemporaryDirectory(prefix="lune-build-") as work:
        cli = Path(work) / ("mygo.exe" if os.name == "nt" else "mygo")
        go("build", "-mod=readonly", "-trimpath", "-o", cli, "./cmd/mygo", cwd=mygo, env=env)
        for target in args.targets:
            print(f"Building Lune desktop {VERSION} for {target}", flush=True)
            stage = Path(work) / target
            stage.mkdir()
            for name in ("cmd", "internal", "resources"):
                shutil.copytree(DESKTOP / name, stage / name)
            for name in ("go.mod", "go.sum", "mygo.json"):
                shutil.copyfile(DESKTOP / name, stage / name)
            # The packaging stage resolves both modules against this checkout.
            go("mod", "edit", f"-replace=github.com/afterlune/lune/app={ROOT / 'app'}",
               f"-replace=github.com/afterlune/lune={ROOT}", cwd=stage, env=env)
            build_resources(stage, target, env, mygo, engram, version)
            subprocess.run([cli, "build", "-platform", target.replace("-", "/"), "-version", VERSION,
                            "-o", dest], cwd=stage, env=dict(env, GOFLAGS="-tags=mygo_nowebview"), check=True)
            helpers, ghostty = inspect(dest / target, target, mygo)
            if args.test:
                # A second process observes the desktop's session through the TUI.
                # Keep this test binary outside the shipped application.
                tui = Path(work) / ("lune.exe" if os.name == "nt" else "lune")
                go("build", "-trimpath", "-o", tui, "./app/cmd", cwd=ROOT,
                   env=dict(env, GOWORK=str(ROOT / "go.work")))
                go("test", "-tags=mygo_nowebview", "-count=1", "-timeout=165s", "./...",
                   env=dict(env, LUNE_TEST_BIN=str(helpers), LUNE_TEST_CLI=str(tui),
                            MYGO_GHOSTTY_VT=str(ghostty)))


if __name__ == "__main__":
    main()
