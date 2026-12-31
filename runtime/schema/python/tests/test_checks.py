"""@check in the validate phase.

Each answer of testdata/check_vectors.json, values as Python code may hold
them, and a check of a type whose fields have their own keys in the JSON.
"""

from __future__ import annotations

import datetime
import decimal
import json
from pathlib import Path

import pytest

from superschematic_schema_runtime import parse_schema, validate_type
from superschematic_schema_runtime.validation.checks import check_holds

_VECTORS = json.loads(
    (Path(__file__).parents[4] / "testdata" / "check_vectors.json").read_text(encoding="utf-8")
)


@pytest.mark.parametrize("case", _VECTORS["cases"], ids=lambda case: case["say"])
def test_answers_as_the_vectors_say(case):
    check = {**case["check"], "kinds": _VECTORS["kinds"]}
    assert check_holds(check, case["value"]) is case["holds"]


def test_values_that_python_code_holds():
    kinds = {"starts": "time", "ends": "time", "gross": "decimal", "net": "decimal", "day": "day", "till": "day"}
    berlin = datetime.timezone(datetime.timedelta(hours=1))

    def holds(field, word, other, **value):
        return check_holds({"require": {field: {word: {"field": other}}}, "kinds": kinds}, value)

    nine = datetime.datetime(2026, 1, 1, 9, tzinfo=datetime.timezone.utc)
    assert holds("ends", "eq", "starts", starts=nine, ends=nine.astimezone(berlin))
    assert holds("ends", "eq", "starts", starts="2026-01-01T09:00:00.0009Z", ends=nine)
    assert holds("gross", "gt", "net", gross=decimal.Decimal("9007199254740993"), net="9007199254740992")
    assert holds("till", "gt", "day", day=datetime.date(2028, 2, 28), till="2028-02-29")


def test_a_check_of_a_type_names_its_fields_and_its_errors_their_keys():
    schema = parse_schema(
        {
            "definitions": {
                "Grant": {
                    "x-kind": "type",
                    "type": "object",
                    "properties": {
                        "startsAt": {"type": "string", "x-jsonTag": "starts_at"},
                        "endsAt": {"type": "string", "x-jsonTag": "ends_at", "x-validateMaxLength": 20},
                    },
                    "x-checks": [
                        {
                            "name": "window",
                            "require": {"endsAt": {"gt": {"field": "startsAt"}}},
                            "message": "It has to end after it starts.",
                            "kinds": {"startsAt": "time", "endsAt": "time"},
                        }
                    ],
                }
            }
        }
    )

    def verdict(starts_at, ends_at):
        errors = validate_type(schema, "Grant", {"starts_at": starts_at, "ends_at": ends_at})
        if errors is True:
            return {}
        return {key: [error.validator for error in entries] for key, entries in errors.items()}

    assert verdict("2026-01-01T09:00:00Z", "2026-01-01T09:30:00Z") == {}
    assert verdict("2026-01-01T09:00:00Z", "2026-01-01T09:00:00Z") == {"ends_at": ["window"]}
    # ends_at breaks its own rule, so the check waits.
    assert verdict("2026-01-01T09:00:00Z", "2026-01-01T08:00:00.000Z") == {"ends_at": ["maxLength"]}
