"""Run by TestPythonEnvLoader against the fixture-env-python types package that
the generator wrote into a temp tree. The import goes through the package's
config module, the way a service imports its loader."""

import copy
import dataclasses
import io
import json
import logging
import os
import pickle
import unittest
from unittest import mock

from schemas_types_fixture_env_python import FixtureEnvPythonMode
from schemas_types_fixture_env_python.config import (
    SECRET_MASK,
    EnvConfigError,
    LoadedFixtureEnvPythonConfig,
    SecretValue,
    load_fixture_env_python_config,
)

# Fake values only: nothing here is a credential.
FAKE_SIGNING_KEY = "fake-signing-key-for-loader-test"
FAKE_PROVIDER_KEY = "fake-provider-key-for-loader-test"

REQUIRED = {
    "SERVICE_NAME": "fixture",
    "SIGNING_KEY": FAKE_SIGNING_KEY,
    "UPSTREAM_URL": "http://upstream.internal:9000",
}


def refusal(env: dict[str, str]) -> EnvConfigError:
    try:
        load_fixture_env_python_config(env)
    except EnvConfigError as error:
        return error
    raise AssertionError("expected load_fixture_env_python_config to refuse the environment")


class LoadFixtureEnvPythonConfigTest(unittest.TestCase):
    def test_parses_every_declared_variable_by_its_schema_type(self) -> None:
        config = load_fixture_env_python_config(
            {
                **REQUIRED,
                "PROVIDER_API_KEY": FAKE_PROVIDER_KEY,
                "CALLBACK_URL": "https://callback.internal/hook",
                "PORT": "9001",
                "MAX_TABS": "-3",
                "MAX_UPLOAD_BYTES": "2048",
                "SAMPLE_RATE": "0.25",
                "REFRESH_SECONDS": "+45",
                "ALLOW_VIDEO": "true",
                "PREVIEW_IMAGES": "false",
                "MODE": "queued",
                "VERSION": "v1.2.3",
                "FRAGMENT_LABEL": "composed",
                "WRITER_TOKEN": "written",
                "UNDECLARED": "ignored",
            }
        )
        self.assertIsInstance(config, LoadedFixtureEnvPythonConfig)
        self.assertEqual(config.SERVICE_NAME, "fixture")
        self.assertEqual(config.UPSTREAM_URL, "http://upstream.internal:9000")
        self.assertEqual(config.CALLBACK_URL, "https://callback.internal/hook")
        self.assertEqual(config.PORT, 9001)
        self.assertIs(type(config.PORT), int)
        self.assertEqual(config.MAX_TABS, -3)
        self.assertIs(type(config.MAX_TABS), int)
        self.assertEqual(config.MAX_UPLOAD_BYTES, 2048)
        self.assertEqual(config.SAMPLE_RATE, 0.25)
        self.assertEqual(config.REFRESH_SECONDS, 45)
        self.assertIs(config.ALLOW_VIDEO, True)
        self.assertIs(config.PREVIEW_IMAGES, False)
        self.assertIs(config.MODE, FixtureEnvPythonMode("queued"))
        self.assertEqual(config.VERSION, "v1.2.3")
        self.assertEqual(config.FRAGMENT_LABEL, "composed")
        self.assertEqual(config.WRITER_TOKEN, "written")
        self.assertEqual(config.SIGNING_KEY.reveal(), FAKE_SIGNING_KEY)
        assert config.PROVIDER_API_KEY is not None
        self.assertEqual(config.PROVIDER_API_KEY.reveal(), FAKE_PROVIDER_KEY)
        self.assertNotIn("UNDECLARED", {field.name for field in dataclasses.fields(config)})

    def test_applies_defaults_to_unset_and_empty_variables_and_none_to_the_rest(self) -> None:
        config = load_fixture_env_python_config({**REQUIRED, "PORT": "", "MODE": ""})
        self.assertEqual(config.PORT, 8095)
        self.assertIs(type(config.PORT), int)
        self.assertIs(config.MODE, FixtureEnvPythonMode("direct"))
        self.assertIs(config.ALLOW_VIDEO, False)
        self.assertEqual(config.CALLBACK_URL, "http://localhost:8080")
        self.assertEqual(config.REFRESH_SECONDS, 30)
        self.assertEqual(config.MAX_UPLOAD_BYTES, 1048576)
        self.assertEqual(config.SAMPLE_RATE, 0.5)
        self.assertIsNone(config.MAX_TABS)
        self.assertIsNone(config.PREVIEW_IMAGES)
        self.assertIsNone(config.VERSION)
        self.assertIsNone(config.PROVIDER_API_KEY)
        self.assertEqual(config.WORKER_COUNT, 4)
        self.assertIsNone(config.REGION)
        self.assertIsNone(config.FRAGMENT_LABEL)
        # Required in its own class, optional through Trait<Partial<>>.
        self.assertIsNone(config.WRITER_TOKEN)

    def test_a_missing_required_variable_fails_naming_the_variable(self) -> None:
        error = refusal({"SERVICE_NAME": "fixture", "UPSTREAM_URL": ""})
        self.assertEqual(
            sorted(problem.variable for problem in error.problems),
            ["SIGNING_KEY", "UPSTREAM_URL"],
        )
        self.assertIn("required environment variable SIGNING_KEY is not set", str(error))
        self.assertIn("required environment variable UPSTREAM_URL is not set", str(error))
        self.assertTrue(str(error).startswith("invalid FixtureEnvPythonConfig environment: "))
        self.assertIsInstance(error, ValueError)

    def test_refuses_invalid_values_naming_each_variable_and_never_a_value(self) -> None:
        invalid = {
            "PORT": "80x",
            "MAX_TABS": "1.5",
            "REFRESH_SECONDS": "9007199254740992",
            "SAMPLE_RATE": "1e400",
            "ALLOW_VIDEO": "yes",
            "PREVIEW_IMAGES": "TRUE",
            "MODE": "fast",
            "CALLBACK_URL": "not a url",
        }
        error = refusal({**REQUIRED, **invalid})
        self.assertEqual(sorted(problem.variable for problem in error.problems), sorted(invalid))
        message = str(error)
        self.assertIn("environment variable PORT must be an integer", message)
        self.assertIn("environment variable MAX_TABS must be an integer", message)
        self.assertIn("environment variable REFRESH_SECONDS must be an integer", message)
        self.assertIn("environment variable SAMPLE_RATE must be a number", message)
        self.assertIn("environment variable ALLOW_VIDEO must be true or false", message)
        self.assertIn("environment variable PREVIEW_IMAGES must be true or false", message)
        self.assertIn("environment variable MODE must be one of: direct, queued", message)
        self.assertIn("environment variable CALLBACK_URL is invalid", message)
        for value in invalid.values():
            self.assertNotIn(value, message)
            self.assertNotIn(value, repr(error.problems))

    def test_enforces_number_ranges_and_validate_rules_with_every_other_problem(self) -> None:
        self.assertEqual(load_fixture_env_python_config({**REQUIRED, "WORKER_COUNT": "64"}).WORKER_COUNT, 64)
        self.assertEqual(load_fixture_env_python_config({**REQUIRED, "REGION": "us-east1"}).REGION, "us-east1")
        self.assertEqual(load_fixture_env_python_config({**REQUIRED, "SAMPLE_RATE": "1"}).SAMPLE_RATE, 1)
        error = refusal({**REQUIRED, "WORKER_COUNT": "0", "REGION": "Not A Region", "SAMPLE_RATE": "1.5"})
        self.assertEqual(
            sorted(problem.variable for problem in error.problems),
            ["REGION", "SAMPLE_RATE", "WORKER_COUNT"],
        )
        message = str(error)
        self.assertIn("environment variable WORKER_COUNT is invalid: must be at least 1", message)
        self.assertIn("environment variable REGION is invalid", message)
        self.assertIn("environment variable SAMPLE_RATE is invalid: must be at most 1", message)
        self.assertNotIn("Not A Region", message)
        self.assertNotIn("1.5", message)
        error = refusal({**REQUIRED, "WORKER_COUNT": "65"})
        self.assertEqual([problem.variable for problem in error.problems], ["WORKER_COUNT"])
        self.assertIn("must be at most 64", str(error))
        error = refusal({**REQUIRED, "SAMPLE_RATE": "-0.5"})
        self.assertEqual([problem.variable for problem in error.problems], ["SAMPLE_RATE"])
        self.assertIn("must be at least 0", str(error))

    def test_a_secret_never_shows_in_printed_logged_or_serialized_config(self) -> None:
        config = load_fixture_env_python_config({**REQUIRED, "PROVIDER_API_KEY": FAKE_PROVIDER_KEY})
        stream = io.StringIO()
        logger = logging.getLogger("fixture-env-python-loader-test")
        handler = logging.StreamHandler(stream)
        logger.addHandler(handler)
        try:
            logger.warning("config %s %r", config, config)
            logger.warning("key %s", config.SIGNING_KEY)
        finally:
            logger.removeHandler(handler)
        renderings = [
            repr(config),
            str(config),
            f"{config}",
            f"{config.SIGNING_KEY}",
            f"{config.SIGNING_KEY!r}",
            f"{config.SIGNING_KEY:>40}",
            "%s" % config.SIGNING_KEY,
            str(config.PROVIDER_API_KEY),
            json.dumps(dataclasses.asdict(config), default=str),
            json.dumps(config, default=str),
            repr(copy.deepcopy(config)),
            repr(dataclasses.replace(config)),
            config.SIGNING_KEY.__structlog__(),
            stream.getvalue(),
        ]
        for rendering in renderings:
            self.assertNotIn(FAKE_SIGNING_KEY, rendering)
            self.assertNotIn(FAKE_PROVIDER_KEY, rendering)
        self.assertEqual(json.loads(json.dumps(dataclasses.asdict(config), default=str))["SIGNING_KEY"], SECRET_MASK)
        self.assertIn(SECRET_MASK, repr(config))
        self.assertIsInstance(config.SIGNING_KEY, SecretValue)
        self.assertEqual(config.SIGNING_KEY.reveal(), FAKE_SIGNING_KEY)
        with self.assertRaises(TypeError):
            pickle.dumps(config)

    def test_a_refused_secret_is_named_and_never_printed(self) -> None:
        error = refusal({"SERVICE_NAME": "fixture", "UPSTREAM_URL": REQUIRED["UPSTREAM_URL"], "SIGNING_KEY": ""})
        self.assertEqual([problem.variable for problem in error.problems], ["SIGNING_KEY"])

    def test_the_loaded_config_is_frozen(self) -> None:
        config = load_fixture_env_python_config(REQUIRED)
        with self.assertRaises(dataclasses.FrozenInstanceError):
            config.PORT = 1  # type: ignore[misc]
        with self.assertRaises(AttributeError):
            config.SIGNING_KEY._value = "other"  # type: ignore[misc]

    def test_reads_os_environ_when_no_mapping_is_given(self) -> None:
        with mock.patch.dict(os.environ, {**REQUIRED, "PORT": "7000"}):
            self.assertEqual(load_fixture_env_python_config().PORT, 7000)


if __name__ == "__main__":
    unittest.main()
