"""Tests for ci_database_urls.py: what reads a variable, what a workflow's
steps run and set, and the repository's own ci.yml."""

from __future__ import annotations

import unittest

import ci_database_urls as cdu

HTTP = "SUPERSCHEMATIC_HTTP_RUNTIME_TEST_DATABASE_URL"
ORMGEN = "SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL"

MODULES = ["ir", "runtime/http/go", "extensions/gcp"]

WORKFLOW = f"""\
name: ci

on:
  pull_request:
    branches: [main]

jobs:
  go:
    name: go
    env:
      {ORMGEN}: postgres://job
    strategy:
      matrix:
        shard: [a, b]
    steps:
      - uses: actions/checkout@v7

      - name: Build, vet, test
        # A comment that names {HTTP}: it sets nothing.
        env:
          SHARD: ${{{{ matrix.shard }}}}
        run: |
          export CGO_LDFLAGS=x

          scripts/go-test-shard.sh "$SHARD"

  typescript:
    steps:
      - name: Install the HTTP runtime's dependencies
        working-directory: runtime/http/typescript
        run: bun install --frozen-lockfile

      # A comment between two steps.
      - name: runtime/http/typescript test
        working-directory: runtime/http/typescript
        env:
          # The database.
          {HTTP}: postgres://step
        run: |
          bun install
          bun run test

      - name: rules
        env:
          {ORMGEN}: ""
        run: |
          cd runtime/rules/go
          go vet ./... && go test ./...

  ci-pass:
    needs:
      - go
      - typescript
    steps:
      - name: Example
        if: inputs.tier == 'full'
        run: examples/shop/scripts/check.sh
"""


def problems(files, workflow=WORKFLOW):
    return cdu.problems(files, workflow, MODULES)


class ReadTest(unittest.TestCase):
    def read(self, path, text):
        return sorted(name for _, name in cdu.read_variables({path: text}, MODULES))

    def test_what_reads_a_variable(self) -> None:
        for path, text in [
            ("internal/a_test.go", f'os.Getenv("{ORMGEN}")'),
            ("internal/a_test.go", f'const urlEnv = "{ORMGEN}"'),
            ("runtime/http/rust/tests/a.rs", f'const URL_ENV: &str = "{ORMGEN}";'),
            ("runtime/http/typescript/src/a.test.ts", f"process.env.{ORMGEN} ?? ''"),
            ("runtime/http/typescript/src/a.test.ts", f"const variable = '{ORMGEN}';"),
            ("runtime/x/python/tests/a.py", f'os.environ.get("{ORMGEN}")'),
            ("examples/shop/scripts/check.sh", f'if [ -n "${{{ORMGEN}:-}}" ]; then'),
        ]:
            with self.subTest(text=text):
                self.assertEqual(self.read(path, text), [ORMGEN])

    def test_what_does_not(self) -> None:
        for path, text in [
            ("internal/a_test.go", f"// It runs on {ORMGEN}."),
            ("runtime/http/rust/tests/a.rs", f"//! the database `{ORMGEN}` names"),
            ("internal/a_test.go", f't.Skip("set {ORMGEN} to run this")'),
            ("internal/a_test.go", f'cmd.Env = append(os.Environ(), "{ORMGEN}="+dsn)'),
            # What a test hands the generated tests it runs.
            ("internal/testdata/a.test.ts", "process.env.PARTIES_TEST_DATABASE_URL"),
        ]:
            with self.subTest(text=text):
                self.assertEqual(self.read(path, text), [])

    def test_an_example_names_its_own(self) -> None:
        self.assertEqual(self.read("examples/shop/test/a.ts", "process.env.SHOP_TEST_DATABASE_URL"), ["SHOP_TEST_DATABASE_URL"])


class SuiteTest(unittest.TestCase):
    def test_suites(self) -> None:
        for path, suite in [
            ("internal/generator/a_test.go", cdu.GO),
            ("internal/generator/testdata/a.test.ts", cdu.GO),
            ("extensions/gcp/a_test.go", cdu.GO),
            ("runtime/http/go/identity/store_test.go", cdu.GO),
            ("runtime/rules/go/store_test.go", "runtime/rules/go"),
            ("runtime/http/typescript/src/identity/a.ts", "runtime/http/typescript"),
            ("examples/shop/test/a.ts", "examples/shop"),
        ]:
            with self.subTest(path=path):
                self.assertEqual(cdu.suite_of(path, MODULES), suite)


class StepTest(unittest.TestCase):
    def setUp(self) -> None:
        self.steps = {step.name: step for step in cdu.parse_steps(WORKFLOW)}

    def test_env_is_the_step_s_and_its_job_s(self) -> None:
        self.assertEqual(self.steps["Build, vet, test"].env, {ORMGEN: "postgres://job", "SHARD": "${{ matrix.shard }}"})
        self.assertEqual(self.steps["runtime/http/typescript test"].env, {HTTP: "postgres://step"})
        self.assertEqual(self.steps["runtime/http/typescript test"].job, "typescript")

    def test_an_empty_value_is_none(self) -> None:
        self.assertEqual(self.steps["rules"].env, {})

    def test_shared_rust_checks(self) -> None:
        for group, suite in [
            ("http", "runtime/http/rust"),
            ("http-stores", "runtime/http/rust"),
            ("versiongraph-sqlite", "runtime/versiongraph/rust-engine"),
            ("versiongraph-ordered", "runtime/versiongraph/rust-engine"),
            ("versiongraph-lint", None),
        ]:
            with self.subTest(group=group):
                step = cdu.Step("rust", group, f"scripts/rust-checks.sh {group}", {})
                self.assertEqual([s for s in cdu.RUNNERS if cdu.runs(step, s)], [suite] if suite else [])

    def test_what_a_step_runs(self) -> None:
        for name, suite in [
            ("Build, vet, test", cdu.GO),
            ("runtime/http/typescript test", "runtime/http/typescript"),
            ("rules", "runtime/rules/go"),
            ("Example", "examples/shop"),
        ]:
            with self.subTest(suite=suite):
                self.assertEqual([step for step in self.steps if cdu.runs(self.steps[step], suite)], [name])


class ProblemsTest(unittest.TestCase):
    def test_a_variable_every_step_sets_passes(self) -> None:
        self.assertEqual(
            problems(
                {
                    "internal/a_test.go": f'os.Getenv("{ORMGEN}")',
                    "runtime/http/typescript/src/a.test.ts": f"process.env.{HTTP}",
                }
            ),
            [],
        )

    def test_another_job_s_variable_does_not_count(self) -> None:
        (found,) = problems({"internal/a_test.go": f'os.Getenv("{HTTP}")'})
        self.assertIn(f"internal/a_test.go reads {HTTP}, which no step that runs the Go modules sets: go", found)

    def test_a_second_step_without_it_is_reported(self) -> None:
        again = f"""\
  again:
    steps:
      - name: %s
        working-directory: runtime/http/typescript
        run: bun test src
"""
        files = {"runtime/http/typescript/src/a.test.ts": f"process.env.{HTTP}"}
        (found,) = problems(files, WORKFLOW + again % "once more")
        self.assertIn("does not set: again, 'once more'", found)
        self.assertEqual(problems(files, WORKFLOW + again % next(iter(cdu.BESIDE))), [])

    def test_a_suite_no_step_runs_is_reported(self) -> None:
        (found,) = problems({"runtime/new/rust/tests/a.rs": f'"{ORMGEN}"'})
        self.assertIn("no step of .github/workflows/ci.yml runs the tests of runtime/new/rust", found)


class RepositoryTest(unittest.TestCase):
    def setUp(self) -> None:
        self.workflow = (cdu.ROOT / cdu.WORKFLOW).read_text()
        self.modules = cdu.go_modules()

    def test_every_step_sets_what_its_tests_read(self) -> None:
        self.assertEqual(cdu.problems(cdu.tracked_sources(), self.workflow, self.modules), [])

    def test_the_http_runtimes_are_held_to_theirs(self) -> None:
        # The variables whose tests ran in no CI run.
        read = cdu.read_variables(cdu.tracked_sources(), self.modules)
        for suite, name in [
            ("runtime/http/typescript", HTTP),
            ("runtime/http/typescript", "SUPERSCHEMATIC_IDENTITY_TEST_DATABASE_URL"),
            ("runtime/http/rust", "SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL"),
            ("runtime/http/rust", "SUPERSCHEMATIC_IDENTITY_TEST_DATABASE_URL"),
            (cdu.GO, "SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL"),
        ]:
            self.assertIn((suite, name), read)

    def test_beside_names_steps_there_are(self) -> None:
        names = [step.name.strip("\"'") for step in cdu.parse_steps(self.workflow)]
        for start in cdu.BESIDE:
            self.assertTrue(any(name.startswith(start) for name in names), start)


if __name__ == "__main__":
    unittest.main()
