#!/usr/bin/env python3
"""One version requirement per crate across the repository's Rust manifests.

The repository's Rust crates are not one Cargo workspace: each runtime,
example and provider has its own Cargo.lock, so a [workspace.dependencies]
table cannot hold their shared versions. This check stands in for one. Within
one semver-compatible line of a crate (1.x, 0.11.x, ...), every first-party
Cargo.toml and every Cargo template the generators render must write the same
requirement: `tokio = "1.52.2"` in one place and `tokio = "1"` in another is
reported, `getrandom = "0.2"` beside `getrandom = "0.4.3"` is not, since a
crate may need two incompatible lines at once (a wasm backend, a dependency's
digest traits).

Read are the tracked Cargo.toml files, outside third_party/, testdata/ and
vendored patches/, and the generators' Cargo templates (*cargo*.tmpl), whose
dependency lines are read one at a time because Go template actions make the
file no TOML. A dependency by path, git or workspace has no version to check.

Usage:
  scripts/cargo_versions.py        # list the disagreements; exit 1 if any
"""

from __future__ import annotations

import re
import subprocess
import sys
import tomllib
from collections import defaultdict
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent

# Directories whose manifests are not the repository's own: vendored crates,
# test fixtures and generated golden output.
SKIP_PARTS = {"third_party", "testdata", "patches"}

DEPENDENCY_TABLES = ("dependencies", "dev-dependencies", "build-dependencies")

# A dependency line of a Cargo template: `name = "1.2"` or
# `name = { version = "1.2", ... }`, with an optional trailing comment.
TEMPLATE_LINE = re.compile(r'^\s*([A-Za-z0-9_-]+)\s*=\s*(?:"([^"]*)"|\{(.*)\})\s*(?:#.*)?$')
TEMPLATE_SECTION = re.compile(r"^\s*\[([^\]]+)\]")


def semver_line(requirement: str) -> str:
    """The semver-compatible line a requirement selects: "1" for 1.52.2,
    "0.11" for 0.11.1, "0.0.3" for 0.0.3."""
    parts = requirement.lstrip("^=~ ").split(".")
    if parts[0] != "0":
        return parts[0]
    if len(parts) < 2 or parts[1] != "0":
        return ".".join(parts[:2])
    return ".".join(parts[:3])


def _manifest_requirements(data: dict) -> list[tuple[str, str]]:
    tables = [data.get(name, {}) for name in DEPENDENCY_TABLES]
    for target in data.get("target", {}).values():
        tables.extend(target.get(name, {}) for name in DEPENDENCY_TABLES)
    tables.append(data.get("workspace", {}).get("dependencies", {}))
    found = []
    for table in tables:
        for name, spec in table.items():
            if isinstance(spec, str):
                found.append((name, spec))
            elif isinstance(spec, dict):
                if {"path", "git", "workspace"} & spec.keys() or "version" not in spec:
                    continue
                found.append((spec.get("package", name), spec["version"]))
    return found


def manifest_requirements(path: Path) -> list[tuple[str, str]]:
    """The (crate, requirement) pairs a Cargo.toml declares."""
    with path.open("rb") as handle:
        return _manifest_requirements(tomllib.load(handle))


def template_requirements(text: str) -> list[tuple[str, str]]:
    """The (crate, requirement) pairs a Cargo template's dependency sections
    declare. A requirement a template action writes is not read."""
    found = []
    in_dependencies = False
    for line in text.splitlines():
        section = TEMPLATE_SECTION.match(line)
        if section:
            in_dependencies = section.group(1).split(".")[-1].strip() in DEPENDENCY_TABLES
            continue
        if not in_dependencies:
            continue
        match = TEMPLATE_LINE.match(line)
        if not match:
            continue
        name, plain, inline = match.groups()
        requirement = plain
        if inline is not None:
            if re.search(r"\b(path|git|workspace)\s*=", inline):
                continue
            package = re.search(r'\bpackage\s*=\s*"([^"]+)"', inline)
            if package:
                name = package.group(1)
            version = re.search(r'\bversion\s*=\s*"([^"]+)"', inline)
            if not version:
                continue
            requirement = version.group(1)
        if "{{" in requirement:
            continue
        found.append((name, requirement))
    return found


def tracked_files(root: Path) -> tuple[list[Path], list[Path]]:
    """The tracked manifests and Cargo templates the check reads."""
    listed = subprocess.run(
        ["git", "ls-files", "*Cargo.toml", "*cargo*.tmpl", "*Cargo*.tmpl"],
        cwd=root,
        check=True,
        capture_output=True,
        text=True,
    ).stdout.split()
    manifests, templates = [], []
    for name in listed:
        if SKIP_PARTS & set(Path(name).parts):
            continue
        (templates if name.endswith(".tmpl") else manifests).append(root / name)
    return manifests, templates


def disagreements(
    declared: list[tuple[str, str, str]],
) -> dict[tuple[str, str], dict[str, list[str]]]:
    """Given (crate, requirement, where) triples, the crates whose semver line
    is written more than one way, each requirement with where it is written."""
    by_line: dict[tuple[str, str], dict[str, list[str]]] = defaultdict(lambda: defaultdict(list))
    for crate, requirement, where in declared:
        by_line[(crate, semver_line(requirement))][requirement].append(where)
    return {key: dict(found) for key, found in sorted(by_line.items()) if len(found) > 1}


def collect(root: Path) -> list[tuple[str, str, str]]:
    manifests, templates = tracked_files(root)
    declared = []
    for path in manifests:
        for crate, requirement in manifest_requirements(path):
            declared.append((crate, requirement, str(path.relative_to(root))))
    for path in templates:
        for crate, requirement in template_requirements(path.read_text()):
            declared.append((crate, requirement, str(path.relative_to(root))))
    return declared


def main() -> int:
    found = disagreements(collect(ROOT))
    for (crate, line), requirements in found.items():
        print(f"{crate} {line}.x is required as:")
        for requirement, places in sorted(requirements.items()):
            for place in sorted(set(places)):
                print(f"  {requirement:<12} {place}")
    if found:
        print(f"{len(found)} crate(s) disagree; write one requirement for each.", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
