"""Tests for example_lockfiles.py: the bun.lock reader, the comparison, and
which members a lockfile is held to."""

from __future__ import annotations

import json
import tempfile
import unittest
from pathlib import Path

import example_lockfiles as el

LOCK = """{
  "lockfileVersion": 2,
  "workspaces": {
    "": {
      "name": "@shop/workspace",
    },
    "../../typescript/api": {
      "name": "@shop/api",
      "version": "0.0.0",
      "dependencies": {
        "hono": "4.13.8",
        "odd": "npm:a,}b",
      },
    },
    "types/api": {
      "name": "@shop/api-types",
    },
  },
}
"""

LOCK_PATH = "examples/shop/schemas/dist/bun.lock"
MANIFEST_PATH = "examples/shop/typescript/api/package.json"


def manifest(**changes: object) -> dict:
    return {
        "name": "@shop/api",
        "version": "0.0.0",
        "dependencies": {"hono": "4.13.8", "odd": "npm:a,}b"},
        **changes,
    }


class ParseTest(unittest.TestCase):
    def test_drops_trailing_commas_and_keeps_strings(self) -> None:
        self.assertEqual(
            el.parse_lock('{"a": [1, 2,], "b": {"c": ",}", "d": "\\",]",\n},}'),
            {"a": [1, 2], "b": {"c": ",}", "d": '",]'}},
        )


class CheckTest(unittest.TestCase):
    def check(self, committed: dict | None) -> tuple[int, dict[str, list[str]]]:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            tracked = {LOCK_PATH}
            (root / LOCK_PATH).parent.mkdir(parents=True)
            (root / LOCK_PATH).write_text(LOCK)
            if committed is not None:
                tracked.add(MANIFEST_PATH)
                (root / MANIFEST_PATH).parent.mkdir(parents=True)
                (root / MANIFEST_PATH).write_text(json.dumps(committed))
            return el.check(root, tracked)

    def test_a_match(self) -> None:
        self.assertEqual(self.check(manifest()), (1, {}))

    def test_what_bun_does_not_lock_is_not_compared(self) -> None:
        self.assertEqual(self.check(manifest(version="0.0.1", scripts={"test": "bun test"})), (1, {}))

    def test_each_difference(self) -> None:
        for name, changes, line in [
            (
                "bumped",
                {"dependencies": {"hono": "4.13.26", "odd": "npm:a,}b"}},
                "dependencies.hono: 4.13.26, locked as 4.13.8",
            ),
            (
                "added",
                {"devDependencies": {"pg": "8.23.0"}},
                "devDependencies.pg: 8.23.0, locked as not there",
            ),
            (
                "removed",
                {"dependencies": {"hono": "4.13.8"}},
                "dependencies.odd: not there, locked as npm:a,}b",
            ),
            ("renamed", {"name": "@shop/new"}, "name: @shop/new, locked as @shop/api"),
        ]:
            with self.subTest(name):
                self.assertEqual(
                    self.check(manifest(**changes)),
                    (1, {LOCK_PATH: [f"{MANIFEST_PATH}: {line}"]}),
                )

    def test_a_locked_package_that_is_gone(self) -> None:
        self.assertEqual(
            self.check(None), (0, {LOCK_PATH: [f"{MANIFEST_PATH}: locked, but not a committed file"]})
        )


if __name__ == "__main__":
    unittest.main()
