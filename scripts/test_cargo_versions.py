"""Tests for cargo_versions.py: semver lines, the two readers, and the
repository's own manifests and templates."""

from __future__ import annotations

import unittest

import cargo_versions as cv


class SemverLineTest(unittest.TestCase):
    def test_lines(self) -> None:
        for requirement, line in [
            ("1", "1"),
            ("1.52.2", "1"),
            ("^1.0", "1"),
            ("0.11.1", "0.11"),
            ("0.11", "0.11"),
            ("=0.2.100", "0.2"),
            ("0.0.3", "0.0.3"),
        ]:
            with self.subTest(requirement=requirement):
                self.assertEqual(cv.semver_line(requirement), line)


class ManifestTest(unittest.TestCase):
    def test_reads_every_dependency_table(self) -> None:
        data = {
            "dependencies": {
                "serde": "1.0.228",
                "tokio": {"version": "1.52.2", "features": ["rt"]},
                "local": {"path": "../local"},
                "shared": {"workspace": True},
                "renamed": {"package": "base64", "version": "0.22.1"},
            },
            "dev-dependencies": {"tower": "0.5.3"},
            "target": {"cfg(unix)": {"dependencies": {"libc": "0.2.180"}}},
            "workspace": {"dependencies": {"uuid": "1.28.0"}},
        }
        self.assertEqual(
            sorted(cv._manifest_requirements(data)),
            sorted(
                [
                    ("serde", "1.0.228"),
                    ("tokio", "1.52.2"),
                    ("base64", "0.22.1"),
                    ("tower", "0.5.3"),
                    ("libc", "0.2.180"),
                    ("uuid", "1.28.0"),
                ]
            ),
        )


class TemplateTest(unittest.TestCase):
    def test_reads_dependency_lines_only(self) -> None:
        text = "\n".join(
            [
                "[package]",
                'version = "0.1.0"',
                "[dependencies]",
                'serde_json = "1.0.149" # the codec',
                'tokio = { version = "1", features = [{{if .X}}"net", {{end}}"time"] }',
                'runtime = { package = "superschematic-http-runtime", path = "{{.Path}}" }',
                'pinned = "{{.Version}}"',
                "{{if .Server}}",
                'axum = { version = "0.8.9", optional = true }',
                "{{end}}",
                "[target.'cfg(unix)'.dependencies]",
                'libc = "0.2.180"',
                "[features]",
                'default = "ignored"',
            ]
        )
        self.assertEqual(
            cv.template_requirements(text),
            [
                ("serde_json", "1.0.149"),
                ("tokio", "1"),
                ("axum", "0.8.9"),
                ("libc", "0.2.180"),
            ],
        )


class DisagreementsTest(unittest.TestCase):
    def test_same_line_written_two_ways(self) -> None:
        found = cv.disagreements(
            [
                ("tokio", "1.52.2", "a/Cargo.toml"),
                ("tokio", "1", "b/Cargo.toml"),
                ("getrandom", "0.2.15", "a/Cargo.toml"),
                ("getrandom", "0.4.3", "b/Cargo.toml"),
                ("serde", "1.0.228", "a/Cargo.toml"),
                ("serde", "1.0.228", "b/Cargo.toml"),
            ]
        )
        self.assertEqual(
            found,
            {("tokio", "1"): {"1.52.2": ["a/Cargo.toml"], "1": ["b/Cargo.toml"]}},
        )


class RepositoryTest(unittest.TestCase):
    def test_one_requirement_per_crate_line(self) -> None:
        found = cv.disagreements(cv.collect(cv.ROOT))
        self.assertEqual(
            found,
            {},
            "run scripts/cargo_versions.py and write one requirement for each crate",
        )


if __name__ == "__main__":
    unittest.main()
