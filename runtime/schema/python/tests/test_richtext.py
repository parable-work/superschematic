"""The RichText document's checker and what is read out of one (#1348)."""

from __future__ import annotations

import json
from pathlib import Path

import pytest

from superschematic_schema_runtime.richtext import (
    MAX_NODES,
    RichText,
    RichTextProblem,
    check_rich_text,
    rich_text_plain_text,
    rich_text_refs,
)
from superschematic_schema_runtime.validation.validate import validate_type_errors

_DATA = Path(__file__).resolve().parents[2] / "testdata" / "richtext"
_VALIDATE = json.loads((_DATA / "validate.json").read_text(encoding="utf-8"))
_DERIVE = json.loads((_DATA / "derive.json").read_text(encoding="utf-8"))


def test_the_shared_cases_are_all_there():
    assert len(_VALIDATE) >= 60
    assert len(_DERIVE) >= 20


@pytest.mark.parametrize("case", _VALIDATE, ids=lambda c: c["name"])
def test_the_checker_answers_the_shared_cases(case):
    got = [problem._asdict() for problem in check_rich_text(case["value"], case["spec"])]
    assert got == case["problems"]


@pytest.mark.parametrize("case", _DERIVE, ids=lambda c: c["name"])
def test_a_document_derives_the_shared_cases(case):
    assert rich_text_plain_text(case["doc"]) == case["text"]
    refs = [ref._asdict() for ref in rich_text_refs(case["doc"], case["spec"])]
    assert refs == case["refs"]


def test_the_checker_stops_at_the_node_limit():
    nodes = [{"type": "paragraph"}] * MAX_NODES
    assert check_rich_text({"type": "doc", "content": nodes}) == []
    got = check_rich_text({"type": "doc", "content": [*nodes, {"type": "nope"}, {"type": "nope"}]})
    assert got == [RichTextProblem("/content/20000", "too_large")]


def test_the_parts_of_a_table_count_as_nodes():
    row = {"type": "tableRow", "content": [{"type": "tableCell"}]}

    def table(rows):
        content = [{"type": "tableColumn"}, *[row] * rows]
        return {"type": "doc", "content": [{"type": "table", "content": content}]}

    assert check_rich_text(table(MAX_NODES // 2 - 1)) == []
    got = check_rich_text(table(MAX_NODES // 2))
    assert got == [RichTextProblem("/content/0/content/10000", "too_large")]


def test_a_document_is_the_json_it_was_read_from():
    text = {"type": "text", "text": "hi"}
    document = RichText.new({"type": "paragraph", "content": [text]})
    assert document.check() == []
    assert document.plain_text() == "hi"
    assert [node["type"] for node in document.nodes()] == ["doc", "paragraph", "text"]
    assert json.loads(json.dumps(document)) == document


def test_validate_type_checks_a_rich_text_field():
    schema = {
        "definitions": {
            "Page": {
                "type": "object",
                "x-kind": "type",
                "properties": {
                    "body": {
                        "$ref": "#/definitions/Generic_JSON",
                        "x-rich-text": {
                            "blocks": [
                                {
                                    "name": "Card",
                                    "content": "none",
                                    "attrs": {
                                        "type": "object",
                                        "properties": {
                                            "code": {"type": "string", "pattern": "\\A[a-z]+\\z"}
                                        },
                                    },
                                }
                            ]
                        },
                    }
                },
            },
            "Generic_JSON": {
                "x-scalar": "Generic.JSON",
                "x-typeMapping": {"json_schema": "any"},
            },
        }
    }

    def body(code):
        return {"body": {"type": "doc", "content": [{"type": "Card", "attrs": {"code": code}}]}}

    assert not validate_type_errors(schema, "Page", body("abc"))
    assert not validate_type_errors(schema, "Page", {"body": None})
    errors = validate_type_errors(schema, "Page", body("A1"))["body"]
    assert [(e.validator, e.message) for e in errors] == [
        ("richText", "/content/0/attrs/code: bad_attr")
    ]


def test_half_a_surrogate_pair_and_an_infinity_are_refused():
    # No JSON that every language reads holds these, so no shared case does.
    own = {"name": "Own", "content": "none", "attrs": {"properties": {"n": {"type": "number"}}}}
    spec = {"x-rich-text": {"blocks": [own]}}

    def problems(text, n):
        paragraph = {"type": "paragraph", "content": [{"type": "text", "text": text}]}
        doc = {"type": "doc", "content": [paragraph, {"type": "Own", "attrs": {"n": n}}]}
        return [(p.path, p.code) for p in check_rich_text(doc, spec)]

    bad = [("/content/0/content/0/text", "not_a_document"), ("/content/1/attrs/n", "bad_attr")]
    for n in (float("inf"), float("nan"), 10**400):
        assert problems("a\ud800", n) == bad
    assert problems("\U0001f600", 1e300) == []
