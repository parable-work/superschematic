"""What a @check answers for one value.

The schema runtime's validator and the models of every generated types
package judge with this file, so the two never differ, and
testdata/check_vectors.json holds it to the answers of the other languages
and of the databases. It needs nothing but the standard library.

A check is the JSON form of its declaration: name, when, require, message
and kinds, which says how the values of each field it reads compare.
"""

from __future__ import annotations

import datetime
import decimal
import enum
import json
import re
from collections.abc import Iterable, Mapping
from typing import Any, NamedTuple

_GROUPS = ("allOf", "anyOf", "hasValue")

_COMPARISONS = {
    "eq": lambda order: order == 0,
    "ne": lambda order: order != 0,
    "gt": lambda order: order > 0,
    "gte": lambda order: order >= 0,
    "lt": lambda order: order < 0,
    "lte": lambda order: order <= 0,
}

_MOMENT = re.compile(
    r"(\d{4}-\d\d-\d\d)[Tt ](\d\d:\d\d:\d\d)(?:\.(\d+))?(?:[Zz]|([+-])(\d\d):?(\d\d))", re.ASCII
)


class CheckRefusal(NamedTuple):
    """An error of a check: the field it stands under, its validator and its message."""

    field: str
    validator: str
    message: str


def refused_checks(
    checks: Iterable[Mapping[str, Any]], value: Mapping[str, Any], errors: Iterable[str]
) -> list[CheckRefusal]:
    """The errors of the checks that refuse a value, one under each field that require tests.

    value holds each field the value has: a key it lacks was left out.
    errors are the paths of the errors of the value's own fields (tags[0]).
    A check that reads such a field is not judged, since that field holds
    nothing to compare.
    """
    failed = {re.split(r"[.\[]", path, maxsplit=1)[0] for path in errors}
    return [
        CheckRefusal(field, check["name"], check["message"])
        for check in checks
        if failed.isdisjoint(check.get("kinds", {})) and not check_holds(check, value)
        for field in sorted(_tested(check["require"]))
    ]


def check_holds(check: Mapping[str, Any], value: Mapping[str, Any]) -> bool:
    """Whether a check allows a value: when does not hold for it, or require does.

    A check from the class that the value is a view of says nothing of a
    value that lacks a field it reads: what a write leaves out is unchanged,
    not empty.
    """
    kinds = check.get("kinds", {})
    if check.get("from") and any(field not in value for field in kinds):
        return True
    when = check.get("when")
    return (when is not None and not _holds(when, kinds, value)) or _holds(check["require"], kinds, value)


def _tested(condition: Mapping[str, Any]) -> set[str]:
    """The fields a condition tests. One that is only compared with is none."""
    fields = {field for field in condition if field not in _GROUPS}
    fields.update(*condition.get("hasValue", {}).values())
    for part in (*condition.get("allOf", ()), *condition.get("anyOf", ())):
        fields |= _tested(part)
    return fields


def _has(field: str, kinds: Mapping[str, str], value: Mapping[str, Any]) -> bool:
    # An empty text and an empty list are values. None is one only in a
    # field that holds any JSON.
    return field in value and (value[field] is not None or kinds.get(field) == "json")


def _holds(condition: Mapping[str, Any], kinds: Mapping[str, str], value: Mapping[str, Any]) -> bool:
    for key, part in condition.items():
        if key == "allOf":
            held = all(_holds(each, kinds, value) for each in part)
        elif key == "anyOf":
            held = any(_holds(each, kinds, value) for each in part)
        elif key == "hasValue":
            counts = ((word, len(fields), sum(_has(field, kinds, value) for field in fields)) for word, fields in part.items())
            held = all(count == 1 if word == "exactlyOne" else count in (0, of) for word, of, count in counts)
        else:
            # A value alone is what the field must equal.
            tests = part if isinstance(part, Mapping) else {"eq": part}
            held = all(_test_holds(key, word, operand, kinds, value) for word, operand in tests.items())
        if not held:
            return False
    return True


def _test_holds(field: str, word: str, operand: Any, kinds: Mapping[str, str], value: Mapping[str, Any]) -> bool:
    there = _has(field, kinds, value)
    kind = kinds.get(field, "text")
    if word == "isNull":
        return there != operand
    if word in ("in", "notIn"):
        among = there and any(_compare(value[field], entry, kind) == 0 for entry in operand)
        return among == (word == "in")
    if word == "between":
        return _test_holds(field, "gte", operand[0], kinds, value) and _test_holds(field, "lte", operand[1], kinds, value)
    other = operand["field"] if isinstance(operand, Mapping) else None
    there_too = other is None or _has(other, kinds, value)
    if not there or not there_too:
        # One side with a value and one without are not the same, and
        # nothing else is true of them.
        return word == "ne" and there != there_too
    return _COMPARISONS[word](_compare(value[field], operand if other is None else value[other], kind))


def _compare(a: Any, b: Any, kind: str) -> int:
    """Below 0, 0 for the same, and above."""
    x, y = _comparable(a, kind), _comparable(b, kind)
    return (x > y) - (x < y)


def _comparable(value: Any, kind: str) -> Any:
    if kind in ("whole", "decimal"):
        return decimal.Decimal(str(value))
    if kind == "float":
        return float(value)
    if kind == "time":
        return _milliseconds(value)
    if kind == "bool":
        return bool(value)
    text = _text(value)
    return _id(text) if kind == "id" else text


_BASE62 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"


def _id(text: str) -> str:
    """An id as the hexadecimal digits of its UUID, whichever of its two forms text is.

    One has hyphens, and its letters may be large or small. The short one is
    in base 62, which tells large letters from small.
    """
    digits = text.replace("-", "").lower()
    if re.fullmatch(r"[0-9a-f]{32}", digits):
        return digits
    if not re.fullmatch(r"[0-9A-Za-z]{1,22}", text):
        return text
    number = 0
    for letter in text:
        number = number * 62 + _BASE62.index(letter)
    return f"{number:032x}"


def _text(value: Any) -> str:
    """A value's canonical text: what it is in JSON, without quotes."""
    if isinstance(value, enum.Enum):
        value = value.value
    if isinstance(value, datetime.datetime):
        return value.date().isoformat()
    if isinstance(value, (str, datetime.date)):
        return str(value)
    if isinstance(value, (dict, list, tuple, bool)):
        return json.dumps(value)
    return str(value)


_EPOCH = datetime.datetime(1970, 1, 1, tzinfo=datetime.timezone.utc)


def _milliseconds(value: Any) -> int:
    """A moment in whole milliseconds. Finer digits are cut off, not rounded."""
    if isinstance(value, datetime.datetime):
        at = value if value.tzinfo is not None else value.replace(tzinfo=datetime.timezone.utc)
        return (at - _EPOCH) // datetime.timedelta(milliseconds=1)
    match = _MOMENT.fullmatch(str(value))
    if match is None:
        raise ValueError(f"{value!r} is no date-time")
    day, time, part, sign, hours, minutes = match.groups()
    at = datetime.datetime.fromisoformat(f"{day}T{time}+00:00")
    offset = datetime.timedelta(hours=int(hours or 0), minutes=int(minutes or 0))
    at = at + offset if sign == "-" else at - offset
    return (at - _EPOCH) // datetime.timedelta(milliseconds=1) + int(f"{part or ''}000"[:3])
