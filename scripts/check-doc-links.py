"""Check local file and section links in the public Markdown guides."""

import re
import subprocess
import sys
from pathlib import Path
from urllib.parse import unquote, urlsplit

ROOT = Path(__file__).resolve().parent.parent
INLINE_LINK = re.compile(r"\]\(\s*(?:<([^>]+)>|([^\s)]+))(?:\s+[\"'][^)]*[\"'])?\s*\)")
HEADING = re.compile(r"^ {0,3}#{1,6}\s+(.+?)\s*#*\s*$")


def markdown_lines(path):
    fence = None
    for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
        match = re.match(r"^ {0,3}(`{3,}|~{3,})", line)
        if match:
            marker = match.group()
            if fence is None:
                fence = marker
            elif marker[0] == fence[0] and len(marker) >= len(fence):
                fence = None
            continue
        if fence is None:
            yield number, line


def anchors(path):
    found = set()
    for _, line in markdown_lines(path):
        match = HEADING.match(line)
        if not match:
            continue
        title = match.group(1).lower()
        slug = re.sub(r"[^\w\- ]", "", title).replace(" ", "-")
        unique = slug
        index = 0
        while unique in found:
            index += 1
            unique = f"{slug}-{index}"
        found.add(unique)
    return found


def main():
    tracked = subprocess.check_output(
        ["git", "ls-files", "-z", "--cached", "--others", "--exclude-standard"],
        cwd=ROOT,
    ).decode().split("\0")
    failures = []
    known_anchors = {}
    for name in sorted(set(tracked)):
        if not name.endswith(".md") or name.startswith("core/docs/launch/"):
            continue
        source = ROOT / name
        if not source.is_file():
            continue
        for number, line in markdown_lines(source):
            for match in INLINE_LINK.finditer(line):
                location = urlsplit(match.group(1) or match.group(2))
                if location.scheme or location.netloc:
                    continue
                target = source.parent / unquote(location.path) if location.path else source
                target = target.resolve()
                if not target.is_relative_to(ROOT) or not target.exists():
                    failures.append(f"{name}:{number}: missing local target {match[0]}")
                elif target.suffix == ".md" and location.fragment:
                    if target not in known_anchors:
                        known_anchors[target] = anchors(target)
                    if unquote(location.fragment).lower() not in known_anchors[target]:
                        failures.append(f"{name}:{number}: missing heading {match[0]}")
    if failures:
        print(*failures, sep="\n", file=sys.stderr)
        return 1
    print("Local documentation links are valid.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
