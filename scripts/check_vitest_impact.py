#!/usr/bin/env python3
"""Check an advisory test-impact selection against two Vitest JSON runs.

Keep the tests fixed and change their implementation. Run the same files
on both sides. Never use the selection to choose the comparison files.
"""
import argparse
from collections import Counter
import json
from pathlib import Path
import sys


def files(values):
    if not isinstance(values, list) or not all(
        isinstance(item, str) and item and item != "." and not item.startswith("/")
        and ".." not in item.split("/") and Path(item).as_posix() == item
        for item in values
    ):
        raise ValueError("expected a list of repository-relative paths")
    if len(set(values)) != len(values):
        raise ValueError("duplicate test file")
    return set(values)


def results(report, root):
    by_file = {}
    for suite in report["testResults"]:
        path = Path(suite["name"])
        if not path.is_absolute():
            raise ValueError("expected absolute paths in the Vitest JSON report")
        name = path.relative_to(root).as_posix()
        if name in by_file:
            raise ValueError(f"multiple results for {name}. Compare one project at a time.")
        if suite["status"] not in ("passed", "failed"):
            raise ValueError(f"no result for {name}")
        by_file[name] = suite
    if not by_file:
        raise ValueError("no Vitest results")
    return by_file


def assertions(suite, name):
    cases = suite["assertionResults"]
    if not isinstance(cases, list) or any(
        not isinstance(case["fullName"], str) or not case["fullName"] for case in cases
    ):
        raise ValueError(f"missing test name in {name}")
    return cases


def compare(impact, inventory, before, after):
    """Return observed regressions. A partial run says nothing about other files."""
    tests, selected = files(inventory), files(impact["selected"])
    if impact["kind"] != "vitest" or impact["mode"] not in ("candidates", "full"):
        raise ValueError("expected a Vitest test-impact report")
    if len(tests) != impact["total"] or not selected <= tests:
        raise ValueError("selection does not match the test inventory")
    if impact["mode"] == "full" and selected != tests:
        raise ValueError("full selection is incomplete")
    shards = impact["shards"]
    if not isinstance(shards, list) or not all(isinstance(shard, list) for shard in shards):
        raise ValueError("invalid shards")
    if files([name for shard in shards for name in shard]) != selected:
        raise ValueError("shards do not cover the selection exactly once")
    if not before or before.keys() != after.keys() or not before.keys() <= tests:
        raise ValueError("both runs must cover the same files in the inventory")

    failures = {}
    load_errors = []
    for name, old in before.items():
        new = after[name]
        prior, fixed = assertions(old, name), assertions(new, name)
        passed = [a["fullName"] for a in fixed if a["status"] == "passed"]
        if new["status"] != "passed" or not passed:
            raise ValueError(f"expected passing tests on the fixed revision in {name}")
        failed = [a["fullName"] for a in prior if a["status"] == "failed"]
        if prior and Counter(a["fullName"] for a in prior) != Counter(a["fullName"] for a in fixed):
            raise ValueError(f"test cases changed in {name}")
        if not prior and old["status"] == "passed":
            raise ValueError(f"no test cases in {name}")
        if failed:
            if Counter(failed) - Counter(passed):
                raise ValueError(f"missing or skipped failing tests on the fixed revision in {name}")
            failures[name] = len(failed)
        elif old["status"] == "failed":
            # A file may fail during collection without exercising any assertion.
            load_errors.append(name)

    required = failures.keys() | set(load_errors)
    if not required:
        raise ValueError("no observed failures to check against the selection")
    return {
        "mode": impact["mode"],
        "inventory": len(tests),
        "selected": len(selected),
        "filesCompared": len(before),
        "filesUnobserved": len(tests) - len(before),
        "failedThenPassed": failures,
        "suiteErrors": sorted(load_errors),
        "missed": sorted(required - selected),
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, required=True, help="repository root for both runs")
    parser.add_argument("--before-root", type=Path, help="override the first run's root")
    for name in ("impact", "tests", "before", "after"):
        parser.add_argument("--" + name, type=Path, required=True)
    args = parser.parse_args()

    def read(path):
        return json.loads(path.read_text(encoding="utf-8"))

    try:
        before = results(read(args.before), (args.before_root or args.root).absolute())
        fixed = read(args.after)
        if fixed["success"] is not True:
            raise ValueError("the fixed revision did not pass")
        report = compare(read(args.impact), read(args.tests), before, results(fixed, args.root.absolute()))
    except (KeyError, OSError, TypeError, ValueError) as error:
        parser.error(f"cannot compare runs. {error}")
    print(json.dumps(report, sort_keys=True, indent=2))
    return 1 if report["missed"] else 0


if __name__ == "__main__":
    sys.exit(main())
