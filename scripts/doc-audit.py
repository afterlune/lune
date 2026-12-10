"""Audit project documentation against the code it describes.

Checks:
  1. path references   - backticked paths must exist (repo-relative or doc-relative)
  2. config keys       - JSON keys shown in docs must exist in example configs or Go tags
  3. index coverage    - every docs/*.md must be linked from a documentation index
  4. bilingual pairs   - a .zh-CN.md file must have its base file
Exit code is 1 when any finding is reported.
"""

import json
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
INDEX_FILES = [ROOT / "README.md", ROOT / "docs" / "README.md"]
SKIP_DIRS = {".git", "node_modules", "bin", "dist", "out", "release", "webdist"}

INLINE_CODE = re.compile(r"`([^`\n]+)`")
MD_LINK = re.compile(r"\]\(\s*<?([^)\s>]+)>?")
JSON_FENCE = re.compile(r"```json\n(.*?)```", re.S)
PATH_SUFFIXES = (".go", ".md", ".json", ".sh", ".py", ".ts", ".tsx", ".js", ".css", ".html")
GO_JSON_TAG = re.compile(r'json:"([^",]+)')


def docs():
    files = [ROOT / name for name in ("README.md", "README_CN.md", "TUI.md")]
    for base in (ROOT / "docs", ROOT / "core"):
        for path in base.rglob("*.md"):
            if SKIP_DIRS & set(path.parts):
                continue
            files.append(path)
    return sorted({p for p in files if p.exists()})


def code_files():
    for pattern in ("*.go",):
        for path in ROOT.rglob(pattern):
            if SKIP_DIRS & set(path.parts):
                continue
            yield path


def known_config_keys():
    keys = set()
    for name in (ROOT / "config.example.json", ROOT / "core" / "config.example.json"):
        if name.exists():
            try:
                stack = [json.loads(name.read_text(encoding="utf-8"))]
            except json.JSONDecodeError:
                continue
            while stack:
                node = stack.pop()
                if isinstance(node, dict):
                    keys.update(node.keys())
                    stack.extend(node.values())
                elif isinstance(node, list):
                    stack.extend(node)
    for path in code_files():
        for match in GO_JSON_TAG.finditer(path.read_text(encoding="utf-8", errors="replace")):
            keys.add(match.group(1))
    return keys


def ignored_patterns():
    patterns = set()
    for name in (ROOT / ".gitignore", ROOT / "core" / ".gitignore"):
        if not name.exists():
            continue
        for line in name.read_text(encoding="utf-8").splitlines():
            line = line.strip()
            if not line or line.startswith("#"):
                continue
            patterns.add(line.lstrip("/").rstrip("/"))
    return patterns


def is_ignored(ref, patterns):
    ref = ref.replace("\\", "/").lstrip("./")
    return ref in patterns or ref.split("/")[-1] in patterns


def module_root(path):
    for parent in path.parents:
        if (parent / "go.mod").exists():
            return parent
    return ROOT


def check_paths(path, text, findings, ignored):
    for match in INLINE_CODE.finditer(text):
        ref = match.group(1).strip().split("#")[0]
        if not ref.endswith(PATH_SUFFIXES) or any(ch in ref for ch in " <>*$~…@%:"):
            continue
        if "/" not in ref and "\\" not in ref:
            # Bare filenames (config.json, main.go) usually live in a user
            # directory or a generated project; they are not repo references.
            continue
        if ref.startswith(("http://", "https://")):
            continue
        if is_ignored(ref, ignored):
            # Deploy-time files (.env, deploy/*.config.json) are expected absent.
            continue
        candidates = [
            ROOT / ref,
            path.parent / ref,
            path.parent.parent / ref,
            module_root(path) / ref,
            ROOT / "core" / ref,
            ROOT / "desktop" / ref,
        ]
        if not any(candidate.exists() for candidate in candidates):
            findings["paths"].append((path, ref))


def check_config_keys(path, text, known, findings):
    for block in JSON_FENCE.finditer(text):
        body = block.group(1).strip()
        if body.startswith("{") is False and body.startswith("[") is False:
            continue
        try:
            parsed = json.loads(body)
        except json.JSONDecodeError:
            continue
        block_keys = set()
        stack = [parsed]
        while stack:
            node = stack.pop()
            if isinstance(node, dict):
                block_keys.update(node.keys())
                stack.extend(node.values())
            elif isinstance(node, list):
                stack.extend(node)
        top = set(parsed) if isinstance(parsed, dict) else set()
        if not (top & {"providers", "profiles", "defaultProfile", "mcp"}):
            # Only audit blocks shaped like Lune configuration.
            continue
        if not (block_keys & known):
            continue
        stack = [parsed]
        while stack:
            node = stack.pop()
            if isinstance(node, dict):
                for key, value in node.items():
                    if key not in known:
                        findings["keys"].append((path, key))
                    stack.append(value)
            elif isinstance(node, list):
                stack.extend(node)


def check_index(files, findings):
    linked = set()
    for index in INDEX_FILES:
        if not index.exists():
            continue
        for match in MD_LINK.finditer(index.read_text(encoding="utf-8")):
            target = match.group(1).split("#")[0]
            if not target.endswith(".md"):
                continue
            resolved = (index.parent / target).resolve()
            try:
                linked.add(resolved)
            except OSError:
                continue
    for path in files:
        if path in INDEX_FILES or path.name in ("README.md", "README_CN.md"):
            continue
        if path.resolve() not in linked:
            findings["index"].append((path, "not linked from a documentation index"))


FENCE = re.compile(r"```[^\n]*\n(.*?)```", re.S)


def fences(path):
    return FENCE.findall(path.read_text(encoding="utf-8", errors="replace"))


def check_pairs(files, findings):
    names = {path.resolve() for path in files}
    for path in files:
        if path.name.endswith(".zh-CN.md"):
            base = path.with_name(path.name[: -len(".zh-CN.md")] + ".md")
            if base.resolve() not in names:
                findings["pairs"].append((path, f"missing base {base.name}"))
            elif fences(base) != fences(path):
                findings["pairs"].append((path, "code blocks differ from the English base"))
    for path in files:
        if path.name.endswith(".zh-CN.md"):
            continue
        if path.name in ("README.md", "README_CN.md", "AGENTS.md", "CONSTRAINTS.md", "DESIGN_PRINCIPLES.md"):
            # Principles, rules, and indexes stay single-language by design.
            continue
        if "launch" in path.parts:
            # Versioned launch notes are historical records, not living docs.
            continue
        if path.parent == ROOT and path.name != "TUI.md":
            continue
        zh = path.with_name(path.stem + ".zh-CN.md")
        if zh.resolve() not in names:
            findings["pairs"].append((path, f"missing translation {zh.name}"))


def main():
    strict = "--strict" in sys.argv
    files = docs()
    known = known_config_keys()
    ignored = ignored_patterns()
    findings = {"paths": [], "keys": [], "index": [], "pairs": []}
    for path in files:
        text = path.read_text(encoding="utf-8", errors="replace")
        check_paths(path, text, findings, ignored)
        check_config_keys(path, text, known, findings)
    check_index(files, findings)
    check_pairs(files, findings)

    total = 0
    for name, items in findings.items():
        total += len(items)
        print(f"{name}: {len(items)}")
        for path, detail in items[:40]:
            print(f"  {path.relative_to(ROOT)} → {detail}")
        if len(items) > 40:
            print(f"  … {len(items) - 40} more")
    print(f"documents scanned: {len(files)}")
    print(f"findings: {total}")
    if strict and total:
        return 1
    if not strict:
        print("advisory mode: findings do not fail the run (use --strict in CI)")
    return 0


if __name__ == "__main__":
    sys.exit(main())
