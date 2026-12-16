"""Replay checks with Vitest's JSON reporter format."""
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from check_vitest_impact import compare, results


def suite(state):
    return {
        "status": state,
        "assertionResults": [{"fullName": "avatar shows initials", "status": state}],
    }


class TestReplay(unittest.TestCase):
    def setUp(self):
        self.files = ["avatar.test.ts", "profile.test.ts"]
        self.report = {
            "kind": "vitest", "mode": "candidates", "total": 2,
            "selected": self.files[:1], "shards": [self.files[:1]],
        }

    def replay(self, old, new):
        return compare(self.report, self.files, old, new)

    def test_partial_comparison_reports_unobserved_files(self):
        name = self.files[0]
        data = self.replay({name: suite("failed")}, {name: suite("passed")})
        self.assertEqual(data["failedThenPassed"], {name: 1})
        self.assertEqual(data["missed"], [])
        self.assertEqual(data["filesUnobserved"], 1)

    def test_collection_failure_is_separate_but_still_required(self):
        name = self.files[1]
        data = self.replay({name: {"status": "failed", "assertionResults": []}}, {name: suite("passed")})
        self.assertEqual(data["failedThenPassed"], {})
        self.assertEqual(data["suiteErrors"], [name])
        self.assertEqual(data["missed"], [name])

    def test_incomparable_outputs_are_inconclusive(self):
        first, second = self.files
        old = {first: suite("failed")}
        skipped = suite("passed")
        skipped["assertionResults"][0]["status"] = "pending"
        changed = suite("passed")
        changed["assertionResults"][0]["fullName"] = "a different check"
        for new in [{second: suite("passed")}, {first: skipped}, {first: changed}]:
            with self.subTest(new=new), self.assertRaises(ValueError):
                self.replay(old, new)
        with self.assertRaisesRegex(ValueError, "no observed failures"):
            self.replay({first: suite("passed")}, {first: suite("passed")})

    def test_inconsistent_selection_fails(self):
        name = self.files[0]
        for change in ({"shards": []}, {"shards": [[name], [name]]}, {"mode": "full"}):
            with self.subTest(change=change), self.assertRaises(ValueError):
                compare({**self.report, **change}, self.files, {name: suite("failed")}, {name: suite("passed")})

    def test_duplicate_project_files_do_not_mask_a_failure(self):
        row = {"name": "/repo/test.ts", **suite("passed")}
        with self.assertRaisesRegex(ValueError, "multiple results"):
            results({"testResults": [row, row]}, Path("/repo"))

    def test_cli_compares_two_worktrees_and_detects_missed_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            args = [sys.executable, str(Path(__file__).with_name("check_vitest_impact.py")),
                    "--root", str(root / "fixed"), "--before-root", str(root / "old")]
            def add(name, data):
                file = root / (name + ".json")
                file.write_text(json.dumps(data), encoding="utf-8")
                args.extend(["--" + name, str(file)])
            add("tests", self.files)
            add("impact", self.report)
            for flag, tree in [("before", "old"), ("after", "fixed")]:
                add(flag, {
                    "success": tree == "fixed",
                    "testResults": [
                        {"name": str(root / tree / name),
                         **suite("failed" if tree == "old" and name == self.files[1] else "passed")}
                        for name in self.files
                    ],
                })
            result = subprocess.run(args, capture_output=True, text=True)
            self.assertEqual(result.returncode, 1, result.stderr)
            self.assertEqual(json.loads(result.stdout)["missed"], self.files[1:])


if __name__ == "__main__":
    unittest.main()
