#!/usr/bin/env python3
"""Refuse an example whose bun.lock is behind a package.json it covers.

An example's lockfile is schemas/dist/bun.lock, in a directory the build
generates, while the packages it locks are committed beside it
(typescript/<service>, web/<site>, providers/<name>). A dependency update that
edits one of those manifests alone leaves the lockfile behind, and the
example's frozen install refuses it. Only the full CI tier installs the
examples, so this check catches the same mistake on the pull request.

bun.lock records each workspace member's name and dependency lists. The check
compares them with the member's committed package.json, so it needs neither
Bun nor a build. It reads more strictly than `bun install --frozen-lockfile`,
which lets a removed dependency through. It does not read the members the
build generates: a generator that changes what they depend on still needs the
examples' own checks.

Usage:
  scripts/example_lockfiles.py     # list what is behind; exit 1 if anything is

Python 3.9+, standard library only.
"""

from __future__ import annotations

import json
import posixpath
import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent

SECTIONS = ("dependencies", "devDependencies", "optionalDependencies", "peerDependencies")

# A string, kept as it is, or the comma bun writes before a closing bracket.
TRAILING_COMMA = re.compile(r'("(?:[^"\\]|\\.)*")|,(?=\s*[}\]])')


def parse_lock(text: str) -> dict:
    """A bun.lock: JSON with trailing commas."""
    return json.loads(TRAILING_COMMA.sub(lambda m: m.group(1) or "", text))


def differences(locked: dict, manifest: dict) -> list[str]:
    """What manifest says that the lockfile's record of it does not."""
    found = []
    if locked.get("name") != manifest.get("name"):
        found.append(f"name: {manifest.get('name')}, locked as {locked.get('name')}")
    for section in SECTIONS:
        have, want = locked.get(section) or {}, manifest.get(section) or {}
        for name in sorted(have.keys() | want.keys()):
            if have.get(name) != want.get(name):
                found.append(
                    f"{section}.{name}: {want.get(name, 'not there')}, "
                    f"locked as {have.get(name, 'not there')}"
                )
    return found


def tracked_files(root: Path) -> set[str]:
    listed = subprocess.run(
        ["git", "ls-files", "-z", "examples"], cwd=root, check=True, capture_output=True, text=True
    ).stdout
    return set(filter(None, listed.split("\0")))


def check(root: Path, tracked: set[str]) -> tuple[int, dict[str, list[str]]]:
    """How many committed manifests were compared, and each lockfile that is
    behind with what it is behind on."""
    compared, behind = 0, {}
    for lock in sorted(name for name in tracked if posixpath.basename(name) == "bun.lock"):
        directory = posixpath.dirname(lock)
        found = []
        for member, locked in parse_lock((root / lock).read_text())["workspaces"].items():
            path = posixpath.normpath(posixpath.join(directory, member, "package.json"))
            if path in tracked:
                compared += 1
                manifest = json.loads((root / path).read_text())
                found += [f"{path}: {line}" for line in differences(locked, manifest)]
            elif not path.startswith(directory + "/"):
                found.append(f"{path}: locked, but not a committed file")
        if found:
            behind[lock] = found
    return compared, behind


def main() -> int:
    compared, behind = check(ROOT, tracked_files(ROOT))
    for lock, found in behind.items():
        print(f"{lock} is behind:")
        for line in found:
            print(f"  {line}")
    if behind:
        print(
            "Build each example's schemas, run `bun install` in the lockfile's "
            "directory and commit the bun.lock it writes.",
            file=sys.stderr,
        )
        return 1
    if not compared:
        print("no example lockfile covers a committed package.json", file=sys.stderr)
        return 1
    print(f"{compared} example manifests match their lockfiles")
    return 0


if __name__ == "__main__":
    sys.exit(main())
