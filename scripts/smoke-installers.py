"""Run the public installers against candidate release archives in a temporary home."""

import base64
import os
import platform
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path


SCRIPTS = Path(__file__).resolve().parent
EXE = ".exe" if os.name == "nt" else ""

WINDOWS_RUNNER = r"""
$ErrorActionPreference = 'Stop'
function Invoke-WebRequest {
    param([switch]$UseBasicParsing, [string]$Uri, [string]$OutFile)
    if ($Uri -eq 'https://github.com/afterlune/lune/releases/latest/download/SHA256SUMS') {
        Copy-Item -LiteralPath $env:LUNE_TEST_SUMS -Destination $OutFile
    } elseif ($Uri -eq "https://github.com/afterlune/lune/releases/download/$env:LUNE_TEST_VERSION/$env:LUNE_TEST_ARCHIVE") {
        if ($env:LUNE_TEST_FAIL -eq 'download') { throw 'fixture download failed' }
        Copy-Item -LiteralPath (Join-Path $env:LUNE_TEST_RELEASE $env:LUNE_TEST_ARCHIVE) -Destination $OutFile
    } else {
        throw "Unexpected download URL: $Uri"
    }
}
$originalPath = [Environment]::GetEnvironmentVariable('Path', 'User')
$helperLock = $null
try {
    $bin = Join-Path $env:LOCALAPPDATA 'Programs\lune\bin'
    if ($env:LUNE_TEST_FAIL -eq 'replace') {
        $helperLock = [IO.File]::Open((Join-Path $bin 'lune-sandbox.exe'), 'Open', 'Read', 'None')
    }
    $installer = [IO.File]::ReadAllText($env:LUNE_TEST_INSTALLER)
    & ([scriptblock]::Create($installer))
    foreach ($scope in @('Process', 'User')) {
        $path = [Environment]::GetEnvironmentVariable('Path', $scope)
        if (@($path -split ';' | Where-Object { $_ -eq $bin }).Count -ne 1) {
            throw "Expected the install directory once in $scope PATH."
        }
    }
} finally {
    if ($helperLock) { $helperLock.Dispose() }
    [Environment]::SetEnvironmentVariable('Path', $originalPath, 'User')
}
"""


def posix_fixtures(shims):
    commands = {
        "curl": r"""while [ "$#" -gt 1 ]; do
    case "$1" in
        -o) output=$2; shift 2 ;;
        --proto|--proto-redir) shift 2 ;;
        *) shift ;;
    esac
done
case "$1" in
    https://github.com/afterlune/lune/releases/latest/download/SHA256SUMS)
        cp "$LUNE_TEST_SUMS" "$output" ;;
    "https://github.com/afterlune/lune/releases/download/$LUNE_TEST_VERSION/$LUNE_TEST_ARCHIVE")
        [ "${LUNE_TEST_FAIL:-}" != download ] || exit 22
        cp "$LUNE_TEST_RELEASE/$LUNE_TEST_ARCHIVE" "$output" ;;
    *) printf 'Unexpected download URL: %s\n' "$1" >&2; exit 1 ;;
esac
""",
        "uname": """case "$1" in
    -s) printf '%s\\n' "$LUNE_TEST_SYSTEM" ;;
    -m) printf '%s\\n' "$LUNE_TEST_MACHINE" ;;
    *) exit 1 ;;
esac
""",
        "sysctl": "exit 1\n",
        "mv": """case "${LUNE_TEST_FAIL:-}:$2" in
    replace:*/lune-sandbox) exit 1 ;;
esac
exec "$LUNE_TEST_REAL_MV" "$@"
""",
    }
    for name, script in commands.items():
        path = shims / name
        path.write_text("#!/bin/sh\nset -eu\n" + script)
        path.chmod(0o755)


def check_target(release, target, native):
    with tempfile.TemporaryDirectory(prefix="lune installer ") as temp:
        home = Path(temp)
        checksums = home / "SHA256SUMS"
        install_env = {**os.environ, "LUNE_TEST_RELEASE": str(release), "LUNE_TEST_SUMS": str(checksums)}
        archive = next(release.glob(f"lune-*-{target}.*"))
        version = archive.name.split("-")[1]
        install_env.update(LUNE_TEST_VERSION=version, LUNE_TEST_ARCHIVE=archive.name)

        if target.startswith("windows"):
            install_env.update(LOCALAPPDATA=str(home / "local"), APPDATA=str(home / "roaming"), USERPROFILE=str(home))
            install_env["LUNE_TEST_INSTALLER"] = str(SCRIPTS / "install-release.ps1")
            command = [
                "powershell.exe", "-NoProfile", "-NonInteractive", "-EncodedCommand",
                base64.b64encode(WINDOWS_RUNNER.encode("utf-16-le")).decode("ascii"),
            ]
            script = None
            bin_dir = home / "local/Programs/lune/bin"
            config = home / ".lune/config.json"
            legacy = home / "roaming/lune"
        else:
            system, arch = target.split("-", 1)
            shims = home / "shims"
            shims.mkdir()
            posix_fixtures(shims)
            shell = {"linux-amd64": "bash", "linux-arm64": "fish", "darwin-amd64": "zsh", "darwin-arm64": "zsh"}[target]
            install_env.update(
                HOME=str(home), XDG_CONFIG_HOME=str(home / "config"), ZDOTDIR=str(home / "zsh"),
                SHELL=f"/bin/{shell}", PATH=f"{shims}{os.pathsep}{os.environ['PATH']}",
                LUNE_TEST_SYSTEM="Darwin" if system == "darwin" else "Linux",
                LUNE_TEST_MACHINE="arm64" if arch == "arm64" else "x86_64",
                LUNE_TEST_REAL_MV=shutil.which("mv"),
            )
            command = ["sh"]
            script = (SCRIPTS / "install.sh").read_text()
            bin_dir = home / ".local/bin"
            config = home / ".lune/config.json"
            legacy = home / ("Library/Application Support/lune" if system == "darwin" else "config/lune")

        manifest = (release / "SHA256SUMS").read_text()
        def run(failure="", error=""):
            checksums.write_text({
                "missing": "",
                "hash": "0" * 64 + "  " + archive.name + "\n",
            }.get(failure, manifest))
            env = {**install_env, "LUNE_TEST_FAIL": failure}
            result = subprocess.run(command, input=script, text=True, capture_output=True, env=env, timeout=60)
            output = result.stdout + result.stderr
            if error:
                assert result.returncode and error in output, output
            else:
                assert not result.returncode and version in output, output
            assert not list(bin_dir.glob(".lune-install*")), output
            return output

        run()
        names = ["lune" + EXE, "lune-sandbox" + EXE]
        installed = [(bin_dir / name).read_bytes() for name in names]
        assert '"models"' in config.read_text()
        config.write_text('{"preserved":true}\n')
        old = [b"previous app", b"previous helper"]
        for name, content in zip(names, old):
            (bin_dir / name).write_bytes(content)
        for failure, error in (
            ("missing", "no unique verified package"),
            ("download", "download"),
            ("hash", "SHA-256 mismatch"),
            ("replace", "install"),
        ):
            run(failure, error)
            assert [(bin_dir / name).read_bytes() for name in names] == old, failure
        run()
        assert [(bin_dir / name).read_bytes() for name in names] == installed
        assert config.read_text() == '{"preserved":true}\n'
        config.rename(config.with_name("fixture-config-backup.json"))
        legacy.mkdir(parents=True)
        legacy_settings = legacy / "settings.db"
        legacy_settings.write_bytes(b"legacy OAuth fixture")
        assert "migrate --user-data" in run()
        assert not config.exists()
        assert legacy_settings.read_bytes() == b"legacy OAuth fixture"
        if not EXE:
            profiles = {
                "bash": [home / ".bashrc", home / ".profile"],
                "zsh": [home / "zsh/.zshrc"],
                "fish": [home / "config/fish/conf.d/lune.fish"],
            }[shell]
            for profile in profiles:
                assert profile.read_text().count("# Lune installer") == 1
        if native:
            subprocess.run([sys.executable, str(SCRIPTS / "smoke-lune.py"), str(bin_dir / names[0])], check=True, timeout=90)
    print(f"Installer checks passed for {target}.")


def main():
    release = Path(sys.argv[1]).resolve()
    native_arch = {"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[platform.machine().lower()]
    native = f"{platform.system().lower()}-{native_arch}"
    targets = sys.argv[2:] or [native]
    for target in targets:
        check_target(release, target, target == native)


if __name__ == "__main__":
    main()
