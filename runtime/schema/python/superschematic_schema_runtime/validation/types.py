"""IR dataclasses for the superschematic schema runtime.

Python uses snake_case attributes; the JSON Schema source uses camelCase
``x-*`` extension keys (the JSON reader translates between the two).
"""

from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any, Literal, Union


TypeKind = Literal["object", "input"]
DefinitionKind = Literal["type", "input", "enum"]


@dataclass
class TypeRef:
    name: str
    is_array: bool = False
    elem_non_null: bool = True
    # A list of lists (T[][]): each element of the outer list is a list of
    # ``name``. Requires ``is_array``. Inner lists are never null. Last, so
    # positional construction keeps its meaning.
    is_array_of_arrays: bool = False


@dataclass
class FileUploadConfig:
    max_size: int = 0
    allowed_types: list[str] = field(default_factory=list)
    category: str = ""


@dataclass
class ImageConstraints:
    max_width: int = 0
    max_height: int = 0
    min_aspect_ratio: float | None = None
    max_aspect_ratio: float | None = None
    require_transparency: bool = False


@dataclass
class ScalarDef:
    name: str
    description: str = ""
    primitive: str = "String"
    min_length: int = 0
    max_length: int = 0
    pattern: str = ""
    format: str = ""
    reserved_words: list[str] = field(default_factory=list)
    case_insensitive: bool = False
    reserved_words_case_insensitive: bool = False
    reserved_words_match_partial: bool = False
    minimum: float | None = None
    maximum: float | None = None
    example: str = ""
    file_upload: FileUploadConfig | None = None
    image_constraints: ImageConstraints | None = None
    has_custom_normalize: bool = False
    has_custom_validate: bool = False
    has_custom_parse: bool = False
    type_mappings: dict[str, str] = field(default_factory=dict)

    def is_any_json(self) -> bool:
        """Whether the scalar's value is any JSON value.

        The json_schema type mapping declares it as "any" (Generic.JSON in
        the core catalog). The catalog gives such a scalar the String
        primitive, but a dict, a list, a string, a number and a bool are all
        values, and only None stands for a missing one. Parse and validation
        key the rule off this mapping, not the scalar's name or primitive.
        """
        return self.type_mappings.get("json_schema") == "any"

    def structured_json_type(self) -> str:
        """``"object"`` or ``"array"`` when the scalar's value is a JSON object or
        a JSON array, and ``""`` otherwise.

        The json_schema type mapping declares the shape (Generic.StringMap,
        Geo.Location and Embedding.Vector in the core catalog). The catalog
        gives such a scalar the String primitive, but every generated type holds
        the dict or the list. A scalar that also declares a pattern or a length,
        which are rules on a string, contradicts itself and is not structured: it
        keeps the String primitive's checks until its metadata agrees. Parse and
        validation key the rule off this, not the scalar's name or primitive.
        """
        if self.pattern or self.min_length > 0 or self.max_length > 0:
            return ""
        json_type = self.type_mappings.get("json_schema")
        return json_type if json_type in ("object", "array") else ""


def json_shape_of(value: object) -> str:
    """The JSON shape of a value: ``"object"`` for a dict with string keys,
    ``"array"`` for a list, ``""`` for anything else (a tuple included)."""
    if isinstance(value, dict) and all(isinstance(key, str) for key in value):
        return "object"
    if isinstance(value, list):
        return "array"
    return ""


@dataclass
class MiddlewareConfig:
    rate_limit: int | None = None
    body_limit: int | None = None
    timeout: int | None = None
    encrypted: bool = False


@dataclass
class RelationDef:
    type: str = ""
    field: str = ""


@dataclass
class ArgumentDef:
    name: str
    description: str = ""
    type_ref: TypeRef = field(default_factory=lambda: TypeRef(name=""))
    required: bool = False
    default_value: str | None = None
    is_query: bool = False


@dataclass
class FieldDef:
    name: str
    description: str = ""
    # Human-facing label (JSON Schema `title` key); empty = derive from name.
    title: str = ""
    # Longer-form Markdown explaining what the field is for (`x-purpose`).
    purpose: str = ""
    # Name of the glyph a UI shows for the field (`x-icon`).
    icon: str = ""
    # Input placeholder hint (`x-placeholder` in the legacy form).
    placeholder: str = ""
    json_key: str = ""
    required: bool = False
    auto_generated: bool = False
    default_value: str | None = None
    validate_min: float | None = None
    validate_max: float | None = None
    validate_min_length: int | None = None
    validate_max_length: int | None = None
    validate_list_min: int | None = None
    validate_list_max: int | None = None
    validate_pattern: str = ""
    # A Generic.Decimal's digits in all and after the point, and an
    # Embedding.Vector's length (D84). None means unbounded.
    validate_precision: int | None = None
    validate_scale: int | None = None
    validate_dimensions: int | None = None
    # The members of its enum that the value may hold. None means any.
    validate_in: list[str] | None = None
    arguments: list[ArgumentDef] = field(default_factory=list)
    key: bool = False
    unique: bool = False
    search_field: bool = False
    relation: RelationDef | None = None
    has_many: bool = False
    many_to_many: bool = False
    json_field: bool = False
    secret: bool = False
    ui_hidden: bool = False
    internal_metadata: bool = False
    auth: bool = False
    encrypted: bool = False
    require_ownership: bool = False
    permissions: list[str] = field(default_factory=list)
    rest_method: str = ""
    param_type: str = ""
    middleware: MiddlewareConfig | None = None
    type_ref: TypeRef = field(default_factory=lambda: TypeRef(name=""))
    # The field holds a document (#1348): its JSON Schema with the
    # x-rich-text keyword, the project's own blocks it may hold, whose
    # patterns are in Python's dialect.
    rich_text: dict[str, Any] | None = None


@dataclass
class IndexExpression:
    """A key of an index that is an expression over the table's columns."""

    fields: list[str]
    expression: str
    ops: str | None = None
    desc: bool = False


@dataclass
class IndexDef:
    """An index. Each key is a field's name, after "-" in descending order, or an expression."""

    keys: list[str | IndexExpression] = field(default_factory=list)
    unique: bool = False


@dataclass
class TypeDef:
    name: str
    description: str = ""
    kind: TypeKind = "object"
    fields: list[FieldDef] = field(default_factory=list)
    indexes: list[IndexDef] = field(default_factory=list)
    env_vars: bool = False
    # @allowUnknownFields (D87): a strict parse or serialize accepts a key
    # the type does not declare, and drops it.
    allow_unknown_fields: bool = False
    # @check: what must be true of one whole value, across its fields, in the
    # JSON form of each declaration (validation/checks.py).
    checks: list[dict[str, Any]] = field(default_factory=list)


@dataclass
class EnumValueDef:
    name: str
    description: str = ""
    serialized_as: str = ""


@dataclass
class EnumDef:
    name: str
    owner: str = ""
    description: str = ""
    values: list[EnumValueDef] = field(default_factory=list)


@dataclass
class UnionDef:
    name: str
    description: str = ""
    types: list[str] = field(default_factory=list)
    # A variant union (D149): the sibling field that names the member, and
    # each of its values' member. Empty for a union picked by shape.
    by: str = ""
    arms: dict[str, str] = field(default_factory=dict)


@dataclass
class Import:
    from_: str = ""
    types: list[str] = field(default_factory=list)


@dataclass
class OperationSet:
    operations: list[FieldDef] = field(default_factory=list)
    middleware: MiddlewareConfig | None = None
    encrypted: bool = False


@dataclass
class Schema:
    name: str = ""
    kind: str = ""
    description: str = ""
    root_type: str = ""
    imports: list[Import] = field(default_factory=list)
    scalars: dict[str, ScalarDef] = field(default_factory=dict)
    enums: dict[str, EnumDef] = field(default_factory=dict)
    types: dict[str, TypeDef] = field(default_factory=dict)
    inputs: dict[str, TypeDef] = field(default_factory=dict)
    unions: dict[str, UnionDef] = field(default_factory=dict)
    queries: OperationSet | None = None
    mutations: OperationSet | None = None


# typing.Union, not `|`: this alias is evaluated at import, and a `|` over
# classes is Python 3.10's (requires-python is 3.9).
SchemaInput = Union[Schema, dict[str, Any], str, bytes]


__all__ = [
    "ArgumentDef",
    "DefinitionKind",
    "EnumDef",
    "EnumValueDef",
    "FieldDef",
    "FileUploadConfig",
    "ImageConstraints",
    "IndexDef",
    "IndexExpression",
    "Import",
    "MiddlewareConfig",
    "OperationSet",
    "RelationDef",
    "ScalarDef",
    "Schema",
    "SchemaInput",
    "TypeDef",
    "TypeKind",
    "TypeRef",
    "UnionDef",
]
