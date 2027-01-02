#!/usr/bin/env python3
"""Refuse a database test that ci.yml's jobs would always skip.

A test that needs Postgres reads its URL from a variable, such as
SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, and skips when it is unset, so that
the suite runs on a machine with no database. A CI step that runs the suite
without the variable is green all the same, and cargo does not even count the
test as skipped. The TypeScript and the Rust HTTP runtime's Postgres tests ran
in no CI run for months that way.

So every step of ci.yml that runs a suite must set, in its env or its job's,
each such variable the suite's files read. Checked are the variables named
SUPERSCHEMATIC_*_TEST_DATABASE_URL, and an example's own *_TEST_DATABASE_URL.
A test names other *_TEST_DATABASE_URL variables for the generated tests it
runs, and sets them itself.

A suite is what one test command covers: a runtime's directory, an example,
or the Go modules scripts/go-test-shard.sh runs. A step runs a suite when its
commands go to the suite's directory and call a test command there, or call
the script or make target RUNNERS names. BESIDE names the steps that leave a
suite's database tests to another step on purpose, and why.

Usage:
  scripts/ci_database_urls.py    # list what no step sets; exit 1 if anything

Python 3.9+, standard library only.
"""

from __future__ import annotations

import re
import subprocess
import sys
from dataclasses import dataclass
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
WORKFLOW = ".github/workflows/ci.yml"
SHARDS = "scripts/go-test-shard.sh"

# The suite of the root module and the modules SHARDS lists.
GO = "the Go modules"

SOURCES = re.compile(r"\.(?:go|rs|py|sh|[cm]?[jt]sx?)$")

# A file reads a variable where it names it as a whole string, as
# process.env.NAME or as a shell's $NAME. A comment, a skip's message and the
# "NAME=" + url a test hands a child do none of these.
NAME = r"(?:[A-Z0-9]+_)+TEST_DATABASE_URL"
READ = re.compile(rf"\benv\.({NAME})\b|([\"'])({NAME})\2|\$\{{?({NAME})\b")

TEST_COMMAND = r"\b(?:bun (?:run )?test|cargo test|go test|pytest)\b"

# What runs a suite's tests besides a test command in its directory.
RUNNERS = {
    GO: r"scripts/go-test-shard\.sh(?! --modules)",
    "runtime/http/rust": r"scripts/rust-checks\.sh http(?:-stores)?(?![\w-])",
    "runtime/engine/rust": r"scripts/rules_rust_shards\.py run",
    "runtime/versiongraph/go": r"\bmake versiongraph-scenarios(?![\w-])",
    "runtime/versiongraph/python": r"\bmake versiongraph-scenarios-python\b",
    "runtime/versiongraph/rust-engine": (
        r"\bmake versiongraph-scenarios-rust\b|scripts/rust-checks\.sh versiongraph-(?:sqlite|ordered)\b"
    ),
    "runtime/versiongraph/typescript": r"\bmake versiongraph-scenarios-ts\b",
}

# Steps that run part of a suite without its database, by how their names
# start. Another step has to set the variable all the same.
BESIDE = {
    "Rust engine (its own tests": "the quick tier's pass on SQLite; the full tier's step after it has the database",
    "TypeScript package (wasm32 build": "the quick tier's pass on SQLite; the full tier's step after it has the database",
    "Version-graph package (fmt": "the tests that need no database; the versiongraph job's full tier has it",
    "test (the calendar with jiff": "one test binary, which reads no database",
}


@dataclass
class Step:
    job: str
    name: str
    commands: str  # its run, after a cd to its working-directory
    env: dict[str, str]  # its own and its job's


def _block(text: str, key: str, indent: int) -> str:
    """What the mapping whose keys are at indent holds under key: the rest of
    its line, then the lines deeper than it."""
    found = re.search(rf"^ {{{indent}}}{key}:(.*)\n((?:(?: {{{indent + 1}}}.*)?\n)*)", text, re.MULTILINE)
    return found.group(1).strip() + "\n" + found.group(2) if found else ""


def _env(text: str, indent: int) -> dict[str, str]:
    entries = re.findall(rf"^ {{{indent + 2}}}(\w+): *(.*)$", _block(text, "env", indent), re.MULTILINE)
    return {name: value for name, value in entries if value.strip("'\" ")}


def parse_steps(text: str) -> list[Step]:
    """The steps of a workflow laid out as ci.yml is: a job's key at two
    spaces, its steps' dashes at six and their keys at eight."""
    found = []
    for job in re.split(r"^  (?=[\w-]+:$)", text + "\n", flags=re.MULTILINE)[1:]:
        head, *steps = re.split(r"^      - ", job, flags=re.MULTILINE)
        for step in steps:
            step = " " * 8 + step
            directory = _block(step, "working-directory", 8).strip()
            run = _block(step, "run", 8)
            found.append(
                Step(
                    job=job.split(":", 1)[0],
                    name=_block(step, "name", 8).strip(),
                    commands=(f"cd {directory}\n" if directory else "") + run,
                    env={**_env(head, 4), **_env(step, 8)},
                )
            )
    return found


def go_modules() -> list[str]:
    """Ask the shard script which modules it tests alongside the root."""
    return subprocess.check_output([str(ROOT / SHARDS), "--modules"], text=True).split()


def suite_of(path: str, modules: list[str]) -> str:
    """The suite a file's tests run in: a runtime's directory for a language,
    an example, or the Go modules."""
    parts = path.split("/")
    if any(path.startswith(f"{module}/") for module in modules):
        return GO
    if parts[0] == "runtime":
        return "/".join(parts[:3])
    if parts[0] in ("examples", "packages"):
        return "/".join(parts[:2])
    return GO


def runs(step: Step, suite: str) -> bool:
    if re.search(RUNNERS.get(suite, r"(?!)"), step.commands):
        return True
    directory = re.escape(suite)
    return bool(
        re.search(rf"\bcd {directory}(?![\w/-])[\s\S]*{TEST_COMMAND}", step.commands)
        or re.search(rf"(?<![\w/-]){directory}/scripts/", step.commands)
    )


def read_variables(files: dict[str, str], modules: list[str]) -> dict[tuple[str, str], str]:
    """The first file of each suite that reads each variable."""
    found: dict[tuple[str, str], str] = {}
    for path in sorted(files):
        for match in READ.finditer(files[path]):
            name = match.group(1) or match.group(3) or match.group(4)
            if name.startswith("SUPERSCHEMATIC_") or path.startswith("examples/"):
                found.setdefault((suite_of(path, modules), name), path)
    return found


def problems(files: dict[str, str], workflow: str, modules: list[str]) -> list[str]:
    steps = parse_steps(workflow)
    found = []
    for (suite, name), path in sorted(read_variables(files, modules).items()):
        reads = f"{path} reads {name}"
        running = [step for step in steps if runs(step, suite)]
        if not running:
            found.append(f"{reads}, and no step of {WORKFLOW} runs the tests of {suite}")
            continue
        unset = [step for step in running if name not in step.env]
        if len(unset) == len(running):
            found += [f"{reads}, which no step that runs {suite} sets: {step.job}, {step.name!r}" for step in unset]
            continue
        found += [
            f"{reads}, which a step that runs {suite} does not set: {step.job}, {step.name!r}"
            for step in unset
            if not step.name.startswith(tuple(BESIDE))
        ]
    return found


def tracked_sources() -> dict[str, str]:
    """The tracked source files that name such a variable at all."""
    listed = subprocess.run(
        ["git", "grep", "-lI", "TEST_DATABASE_URL"], cwd=ROOT, check=True, capture_output=True, text=True
    ).stdout
    return {
        path: (ROOT / path).read_text(encoding="utf-8")
        for path in listed.splitlines()
        if SOURCES.search(path) and not path.startswith("scripts/")
    }


def main() -> int:
    found = problems(tracked_sources(), (ROOT / WORKFLOW).read_text(), go_modules())
    for problem in found:
        print(problem, file=sys.stderr)
    if found:
        print(
            f"\nA database test skips without its variable, and the step is green all the same. Set it in the step's env "
            f"in {WORKFLOW}, beside a Postgres the job starts.",
            file=sys.stderr,
        )
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
