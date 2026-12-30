"""The value of a RichText field (#1348).

The document as the row holds it, the check every write is held to, and the
plain text and the references read out of it. The Go (``ir/richtext``),
TypeScript and Rust runtimes have the same, and
``runtime/schema/testdata/richtext`` holds the cases all four run.

This file imports the standard library alone: pygen copies it into each
generated types package whose schema has a RichText field
(``internal/generator/pygen/runtime/richtext.py``, which a test holds to it).
"""

from __future__ import annotations

import re
import sys
from collections.abc import Callable, Iterable, Iterator, Mapping
from typing import Any, NamedTuple, Optional

#: The deepest a block may be, the most nodes a document may have, and the
#: most columns a table.
MAX_DEPTH = 32
MAX_NODES = 20000
MAX_COLUMNS = 64

# What every language reads exactly as a number.
_MAX_SAFE_INTEGER = 2**53 - 1


class RichTextProblem(NamedTuple):
    """One thing wrong with a document: a JSON Pointer into it, and a code."""

    path: str
    code: str

    def __str__(self) -> str:
        return f"{self.path}: {self.code}" if self.path else self.code


class RichTextRef(NamedTuple):
    """A row a document points at."""

    table: str
    key: str


class RichText(dict):  # type: ignore[type-arg]
    """A document, as ProseMirror writes it in JSON.

    It is the dict the JSON is, so a round trip changes nothing. No document
    is ``None``; one with no content is an empty one.
    """

    @classmethod
    def new(cls, *blocks: Mapping[str, Any]) -> RichText:
        """The document with these blocks."""
        return cls(type="doc", attrs={"version": 1}, content=list(blocks))

    def nodes(self) -> Iterator[Mapping[str, Any]]:
        """Every node in document order, the document itself first."""
        return _walk(self)

    def check(self, spec: Optional[Mapping[str, Any]] = None) -> list[RichTextProblem]:
        """Every problem of the document; see :func:`check_rich_text`."""
        return check_rich_text(self, spec)

    def plain_text(self) -> str:
        """The document's text; see :func:`rich_text_plain_text`."""
        return rich_text_plain_text(self)

    def refs(self, spec: Optional[Mapping[str, Any]] = None) -> list[RichTextRef]:
        """The rows the document points at; see :func:`rich_text_refs`."""
        return rich_text_refs(self, spec)

    @classmethod
    def __get_pydantic_core_schema__(cls, source: Any, handler: Any) -> Any:
        """A pydantic field takes any JSON object: the check is the model's."""
        from pydantic_core import core_schema

        def read(value: Any) -> RichText:
            if not isinstance(value, Mapping):
                raise ValueError("not_a_document")
            return value if isinstance(value, cls) else cls(value)

        return core_schema.no_info_plain_validator_function(
            read, serialization=core_schema.plain_serializer_function_ser_schema(dict)
        )

    @classmethod
    def __get_pydantic_json_schema__(cls, schema: Any, handler: Any) -> dict[str, Any]:
        return {"type": "object"}


_Check = Callable[[Any], Optional[str]]


class _Attr(NamedTuple):
    check: _Check
    required: bool = False


class _Node(NamedTuple):
    content: str
    attrs: Mapping[str, _Attr]


# What no database holds: Postgres has no NUL, and no half of a surrogate pair.
_UNSTORABLE = re.compile("[\x00\ud800-\udfff]")


def _storable(text: str) -> bool:
    return _UNSTORABLE.search(text) is None


def _number(value: Any) -> bool:
    """Whether value is a number every language reads: 1e400 is an infinity."""
    return (
        isinstance(value, (int, float))
        and not isinstance(value, bool)
        and abs(value) <= sys.float_info.max
    )


def _whole(value: Any) -> bool:
    return _number(value) and value == value // 1


def _text(least: int, most: int) -> _Check:
    def check(value: Any) -> str | None:
        fits = isinstance(value, str) and least <= len(value) <= most and _storable(value)
        return None if fits else "bad_attr"

    return check


def _integer(least: int, most: int) -> _Check:
    def check(value: Any) -> str | None:
        return None if _whole(value) and least <= value <= most else "bad_attr"

    return check


def _one_of(*texts: str) -> _Check:
    return lambda value: None if isinstance(value, str) and value in texts else "bad_attr"


def _boolean(value: Any) -> str | None:
    return None if isinstance(value, bool) else "bad_attr"


def _url(link: bool) -> _Check:
    def check(value: Any) -> str | None:
        if not isinstance(value, str):
            return "bad_attr"
        return None if is_rich_text_url(value, link) else "bad_url"

    return check


_CONTROLS = re.compile(r"[\x00-\x1f\x7f]")


def is_rich_text_url(text: str, link: bool = True) -> bool:
    """Whether a document may hold text as a url.

    http, https, a path from the site's root and, for a link, mailto and a
    place in the page. A browser reads a scheme with the control characters
    taken out, in any case, and reads a backslash as a slash, so this does
    too. None holds a NUL or half of a surrogate pair, which no text of a
    document may.
    """
    if not _storable(text):
        return False
    plain = _CONTROLS.sub("", text).strip(" ")
    if plain.startswith("/"):
        return not plain.startswith(("//", "/\\"))
    if plain.startswith("#"):
        return link
    scheme, colon, rest = plain.partition(":")
    if not colon or not rest or not scheme.isascii():
        return False
    scheme = scheme.lower()
    return scheme in ("http", "https") or (link and scheme == "mailto")


_ID = _Attr(_text(1, 64))
_ROW = {"table": _Attr(_text(1, 255), True), "key": _Attr(_text(1, 255), True)}
_BLOCKS: dict[str, _Node] = {
    "paragraph": _Node("inline", {}),
    "heading": _Node("inline", {"level": _Attr(_integer(1, 6))}),
    "codeBlock": _Node("code", {"language": _Attr(_text(0, 64))}),
    "blockquote": _Node("blocks", {}),
    "callout": _Node("blocks", {"icon": _Attr(_text(0, 64))}),
    "toggle": _Node("blocks", {"open": _Attr(_boolean)}),
    "bulletList": _Node("listItem", {}),
    "orderedList": _Node(
        "listItem", {"start": _Attr(_integer(-_MAX_SAFE_INTEGER, _MAX_SAFE_INTEGER))}
    ),
    "taskList": _Node("taskItem", {}),
    "listItem": _Node("blocks", {}),
    "taskItem": _Node("blocks", {"checked": _Attr(_boolean)}),
    "horizontalRule": _Node("none", {}),
    "image": _Node(
        "none",
        {
            "src": _Attr(_url(False)),
            "attachment": _Attr(_text(1, 255)),
            "alt": _Attr(_text(0, 1000)),
            "title": _Attr(_text(0, 1000)),
        },
    ),
    "file": _Node(
        "none", {"attachment": _Attr(_text(1, 255), True), "name": _Attr(_text(0, 255))}
    ),
    "columns": _Node("column", {}),
    "column": _Node("blocks", {"width": _Attr(_integer(1, 100))}),
    "table": _Node("table", {"headerRow": _Attr(_boolean), "headerColumn": _Attr(_boolean)}),
    "tableColumn": _Node(
        "none",
        {"align": _Attr(_one_of("left", "center", "right")), "width": _Attr(_integer(1, 10000))},
    ),
    "tableRow": _Node("tableCell", {}),
    "tableCell": _Node("inline", {}),
}
# The blocks that stand only in a parent of their own.
_PARTS = ("listItem", "taskItem", "column", "tableColumn", "tableRow", "tableCell")
_INLINES: dict[str, _Node] = {
    "text": _Node("none", {}),
    "hardBreak": _Node("none", {}),
    "mention": _Node("none", _ROW),
}
_MARKS: dict[str, Mapping[str, _Attr]] = {
    "bold": {},
    "italic": {},
    "underline": {},
    "strike": {},
    "code": {},
    "link": {"href": _Attr(_url(True), True), "title": _Attr(_text(0, 1000))},
    "rowLink": _ROW,
    "comment": {"thread": _Attr(_text(1, 64), True)},
}
_MEMBERS = ("type", "attrs", "content", "marks")


def _matches(value: Any, schema: Mapping[str, Any]) -> bool:
    """Whether value holds to the part of JSON Schema the build writes for an
    attribute. Its patterns are in Python's dialect."""
    types = schema.get("type")
    kind = next((t for t in types if t != "null"), None) if isinstance(types, list) else types
    values = schema.get("enum")
    if values is not None and not any(type(v) is type(value) and v == value for v in values):
        return False
    if isinstance(value, str):
        pattern = schema.get("pattern")
        return (
            kind == "string"
            and _storable(value)
            and _within(len(value), schema, "minLength", "maxLength")
            and (not pattern or re.search(pattern, value) is not None)
        )
    if isinstance(value, bool):
        return kind == "boolean"
    if _number(value):
        return (kind == "number" or (kind == "integer" and _whole(value))) and _within(
            value, schema, "minimum", "maximum"
        )
    if isinstance(value, list):
        items = schema.get("items")
        return (
            kind == "array"
            and _within(len(value), schema, "minItems", "maxItems")
            and (items is None or all(_matches(item, items) for item in value))
        )
    return False


def _within(value: float, schema: Mapping[str, Any], least: str, most: str) -> bool:
    low, high = schema.get(least), schema.get(most)
    return (low is None or value >= low) and (high is None or value <= high)


def _attr_check(schema: Mapping[str, Any]) -> _Check:
    return lambda value: None if _matches(value, schema) else "bad_attr"


def _spec_blocks(spec: Optional[Mapping[str, Any]]) -> list[Mapping[str, Any]]:
    return ((spec or {}).get("x-rich-text") or {}).get("blocks") or []


def _custom(spec: Optional[Mapping[str, Any]]) -> dict[str, _Node]:
    nodes = {}
    for block in _spec_blocks(spec):
        attrs = block.get("attrs") or {}
        required = attrs.get("required") or []
        nodes[block["name"]] = _Node(
            "blocks" if block.get("content") == "blocks" else "none",
            {
                name: _Attr(_attr_check(schema), name in required)
                for name, schema in (attrs.get("properties") or {}).items()
            },
        )
    return nodes


def _pointer(path: str, name: str) -> str:
    return f"{path}/{name.replace('~', '~0').replace('/', '~1')}"


def _kind(node: Any) -> str | None:
    kind = node.get("type") if isinstance(node, Mapping) else None
    return kind if isinstance(kind, str) else None


class _Table:
    """A table as its children are read: its columns, none for one refused
    itself, and whether a row of it was read."""

    def __init__(self, columns: Optional[int]) -> None:
        self.columns = columns
        self.rows = False


class _Checker:
    def __init__(self, custom: Mapping[str, _Node]) -> None:
        self.problems: list[RichTextProblem] = []
        self.custom = custom
        self.ids: set[str] = set()
        self.nodes = 0

    def report(self, path: str, code: str) -> None:
        self.problems.append(RichTextProblem(path, code))

    def members(self, node: Mapping[str, Any], path: str, known: Iterable[str]) -> None:
        for name in sorted(node):
            if node[name] is not None and name not in known:
                self.report(_pointer(path, name), "unknown_attr")

    def attrs(
        self, given: Any, path: str, rules: Mapping[str, _Attr], block: bool, kind: str
    ) -> None:
        if given is not None and not isinstance(given, Mapping):
            self.report(path, "not_a_document")
            return
        values = {name: value for name, value in (given or {}).items() if value is not None}
        names = set(values) | {name for name, attr in rules.items() if attr.required}
        image = kind == "image"
        if image:
            names.add("src")
        for name in sorted(names):
            at = _pointer(path, name)
            if image and name == "src" and ("src" in values) == ("attachment" in values):
                self.report(at, "bad_attr")
                continue
            is_id = block and name == "id"
            attr = _ID if is_id else rules.get(name)
            if name not in values:
                if attr is not None and attr.required:
                    self.report(at, "bad_attr")
                continue
            code = "unknown_attr" if attr is None else attr.check(values[name])
            if code is not None:
                self.report(at, code)
            elif is_id:
                if values[name] in self.ids:
                    self.report(at, "duplicate_id")
                self.ids.add(values[name])

    def marks(self, marks: Any, path: str, place: str) -> None:
        if marks is None:
            return
        if not isinstance(marks, list):
            self.report(path, "not_a_document")
            return
        seen: set[tuple[str, str]] = set()
        for i, mark in enumerate(marks):
            at = f"{path}/{i}"
            kind = _kind(mark)
            if kind is None:
                self.report(at, "not_a_document")
                continue
            rules = _MARKS.get(kind)
            if rules is None:
                self.report(at, "unknown_mark")
                continue
            if place == "none" or (place == "code" and kind != "comment"):
                self.report(at, "wrong_place")
                continue
            attrs = mark.get("attrs")
            thread = attrs.get("thread") if isinstance(attrs, Mapping) else None
            name = (kind, thread if kind == "comment" and isinstance(thread, str) else "")
            if name in seen:
                self.report(at, "duplicate_mark")
            seen.add(name)
            self.members(mark, at, ("type", "attrs"))
            self.attrs(attrs, f"{at}/attrs", rules, False, kind)

    def table(self, content: Any, path: str) -> _Table:
        """A table is empty, or has columns, no more than it may, and rows (#1348)."""
        kinds = [_kind(child) for child in _list(content)]
        columns = kinds.count("tableColumn")
        if kinds and (not 0 < columns <= MAX_COLUMNS or "tableRow" not in kinds):
            self.report(path, "bad_table")
            return _Table(None)
        return _Table(columns)

    def content(
        self, content: Any, path: str, place: str, depth: int, table: Optional[_Table] = None
    ) -> None:
        """The children of a node, table its shape when it is a table."""
        if content is None:
            return
        if not isinstance(content, list):
            self.report(path, "not_a_document")
            return
        for i, node in enumerate(content):
            if self.nodes > MAX_NODES:
                return
            self.node(node, f"{path}/{i}", place, depth, table)

    def node(self, node: Any, path: str, place: str, depth: int, table: Optional[_Table]) -> None:
        self.nodes += 1
        if self.nodes > MAX_NODES:
            self.report(path, "too_large")
            return
        kind = _kind(node)
        if kind is None:
            self.report(path, "not_a_document")
            return
        block = kind not in _INLINES
        rule = _INLINES.get(kind) or _BLOCKS.get(kind) or self.custom.get(kind)
        if rule is None:
            self.report(path, "unknown_type")
            return
        if block and depth > MAX_DEPTH:
            self.report(path, "too_deep")
            return
        after_row = table is not None and table.rows
        allowed = {
            "blocks": block and kind not in _PARTS,
            "inline": not block,
            "code": kind == "text",
            "table": kind == "tableRow" or (kind == "tableColumn" and not after_row),
            "none": False,
        }.get(place, kind == place)
        if not allowed:
            self.report(path, "wrong_place")
        # What a node that holds nothing holds is not read further, so
        # nesting that no rule about depth counts goes no deeper than one.
        if place == "none":
            return
        if table is not None and kind == "tableRow":
            table.rows = True
            if table.columns not in (None, len(_list(node.get("content")))):
                self.report(path, "bad_table")
        shape = self.table(node.get("content"), path) if kind == "table" else None
        if kind == "text":
            self.members(node, path, (*_MEMBERS, "text"))
            text = node.get("text")
            if not isinstance(text, str) or not _storable(text):
                self.report(f"{path}/text", "not_a_document")
            elif not text:
                self.report(f"{path}/text", "empty_text")
        else:
            self.members(node, path, _MEMBERS)
        self.attrs(node.get("attrs"), f"{path}/attrs", rule.attrs, block, kind)
        marks = "none" if block else "code" if place == "code" else "inline"
        self.marks(node.get("marks"), f"{path}/marks", marks)
        depth = depth + 1 if block else depth
        self.content(node.get("content"), f"{path}/content", rule.content, depth, shape)


def check_rich_text(value: Any, spec: Optional[Mapping[str, Any]] = None) -> list[RichTextProblem]:
    """Every problem of value as a document of a field whose JSON Schema is spec.

    They are in document order: a node's own first, then its attributes' by
    name, its marks' and its content's. ``None`` is no document, and a
    problem only of a field that spec says takes none.
    """
    if value is None:
        required = spec is not None and spec.get("type") == "object"
        return [RichTextProblem("", "not_a_document")] if required else []
    if _kind(value) != "doc":
        return [RichTextProblem("", "not_a_document")]
    checker = _Checker(_custom(spec))
    checker.members(value, "", _MEMBERS)
    attrs = value.get("attrs")
    if isinstance(attrs, Mapping):
        checker.members(attrs, "/attrs", ("version",))
        version = attrs.get("version")
        if version is not None and not (_number(version) and version == 1):
            checker.report("/attrs/version", "unknown_version")
    elif attrs is not None:
        checker.report("/attrs", "not_a_document")
    checker.marks(value.get("marks"), "/marks", "none")
    checker.content(value.get("content"), "/content", "blocks", 1)
    return checker.problems


def rich_text_messages(problems: list[RichTextProblem]) -> list[str]:
    """The problems as a refusal of the field lists them, each its path and code.

    Past the first twenty it says how many are left.
    """
    messages = [str(problem) for problem in problems[:20]]
    if len(problems) > len(messages):
        messages.append(f"and {len(problems) - len(messages)} more")
    return messages


def _walk(node: Any) -> Iterator[Mapping[str, Any]]:
    if isinstance(node, Mapping):
        yield node
        yield from (inner for child in _list(node.get("content")) for inner in _walk(child))


def _list(value: Any) -> list[Any]:
    return value if isinstance(value, list) else []


def _attrs(node: Mapping[str, Any]) -> Mapping[str, Any]:
    attrs = node.get("attrs")
    return attrs if isinstance(attrs, Mapping) else {}


def rich_text_plain_text(value: Any) -> str:
    """A document's plain text.

    The text of each text block and of each cell of a table, an image's alt
    and a file's name, a line each, empty ones left out.
    """
    lines = []
    for node in _walk(value):
        kind = node.get("type")
        line: Any = None
        if kind in ("paragraph", "heading", "codeBlock", "tableCell"):
            line = "".join(
                "\n" if _kind(child) == "hardBreak" else str(child.get("text") or "")
                for child in _list(node.get("content"))
                if _kind(child) in ("text", "hardBreak")
            )
        elif kind == "image":
            line = _attrs(node).get("alt")
        elif kind == "file":
            line = _attrs(node).get("name")
        if isinstance(line, str) and line:
            lines.append(line)
    return "\n".join(lines)


def rich_text_refs(value: Any, spec: Optional[Mapping[str, Any]] = None) -> list[RichTextRef]:
    """The rows a document points at, each once, by table then key.

    Its links to rows, its mentions, and the references of the field's own
    blocks.
    """
    refs = set()
    blocks = {block["name"]: block.get("refs") or [] for block in _spec_blocks(spec)}

    def add(table: Any, key: Any) -> None:
        if isinstance(table, str) and isinstance(key, str) and table and key:
            refs.add(RichTextRef(table, key))

    for node in _walk(value):
        kind, attrs = _kind(node) or "", _attrs(node)
        if kind == "mention":
            add(attrs.get("table"), attrs.get("key"))
        for ref in blocks.get(kind, []):
            add(ref["table"], attrs.get(ref["attr"]))
        for mark in _list(node.get("marks")):
            if _kind(mark) == "rowLink":
                add(_attrs(mark).get("table"), _attrs(mark).get("key"))
    return sorted(refs)
