"""Schema-driven validation."""

from __future__ import annotations

import json
import math
import re
from typing import Any

from .. import ValidationError
from ..errors import (
    ValidationErrors,
    append_field_error,
    has_errors as _has_errors,
    new_validation_errors,
)
from ..richtext import check_rich_text, rich_text_messages
from .checks import refused_checks
from .pattern import compile_pattern
from .registry import ScalarValidatorRegistry, create_default_scalar_validator_registry
from .resolver import resolve_schema
from .types import FieldDef, ScalarDef, Schema, SchemaInput, TypeDef, UnionDef, json_shape_of


_BUILTIN_SCALARS = frozenset({"String", "Int", "Float", "Boolean", "ID"})

_default_registry: ScalarValidatorRegistry | None = None


def _get_default_registry() -> ScalarValidatorRegistry:
    global _default_registry
    if _default_registry is None:
        _default_registry = create_default_scalar_validator_registry()
    return _default_registry


class ValidationOptions:
    """Options bag accepted by ``validate_type_errors`` / ``validate_input_errors``."""

    __slots__ = ("scalar_registry",)

    def __init__(self, scalar_registry: ScalarValidatorRegistry | None = None) -> None:
        self.scalar_registry = scalar_registry


def _resolve_registry(options: ValidationOptions | None) -> ScalarValidatorRegistry:
    if options is not None and options.scalar_registry is not None:
        return options.scalar_registry
    return _get_default_registry()


def _is_object(value: Any) -> bool:
    return isinstance(value, dict)


def _to_object(value: Any) -> dict[str, Any]:
    return value if _is_object(value) else {}


def _to_number(value: Any) -> float | None:
    if isinstance(value, bool):
        return None
    if isinstance(value, (int, float)):
        return float(value)
    return None


def _resolve_ref_kind(schema: Schema, type_name: str) -> str:
    if type_name in schema.scalars:
        return "scalar"
    if type_name in schema.enums:
        return "enum"
    if type_name in schema.types:
        return "type"
    if type_name in schema.inputs:
        return "input"
    return "builtin"


def _set_field_errors(
    errors: ValidationErrors, key: str, field_errors: list[ValidationError]
) -> None:
    if field_errors:
        errors[key] = list(field_errors)


def _add_nested_errors(
    errors: ValidationErrors, key: str, nested: ValidationErrors
) -> None:
    if _has_errors(nested):
        errors[key] = nested


def _validate_enum_value(
    schema: Schema, enum_name: str, value: Any, part: list[str] | None = None
) -> list[ValidationError]:
    """Check a value against its enum, and against the part of it that ``in`` allows."""
    if not isinstance(value, str):
        return [ValidationError(validator="type", message=f"{enum_name} must be a string.")]
    enum_def = schema.enums.get(enum_name)
    if enum_def is None:
        return []
    for enum_value in enum_def.values:
        candidate = enum_value.serialized_as or enum_value.name
        if candidate == value:
            if part is not None and value not in part:
                return [ValidationError(validator="in", message=f"must be one of: {', '.join(part)}")]
            return []
    return [
        ValidationError(
            validator="enum", message=f"{enum_def.name} must be one of the allowed values."
        )
    ]


def _validate_string_constraints(
    scalar: ScalarDef,
    value: Any,
    apply_required: bool,
    registry: ScalarValidatorRegistry,
) -> list[ValidationError]:
    # A value of another JSON type is "type", required or not, and its
    # length and format are not checked.
    if not isinstance(value, str):
        return [ValidationError(validator="type", message=f"{scalar.name} must be a string.")]
    if value == "" and apply_required:
        return [ValidationError(validator="required", message=f"{scalar.name} is required.")]

    errors: list[ValidationError] = []

    if scalar.min_length > 0 and len(value) < scalar.min_length:
        errors.append(
            ValidationError(
                validator="minLength",
                message=f"{scalar.name} must be at least {scalar.min_length} characters.",
            )
        )
    if scalar.max_length > 0 and len(value) > scalar.max_length:
        errors.append(
            ValidationError(
                validator="maxLength",
                message=f"{scalar.name} must be at most {scalar.max_length} characters.",
            )
        )
    if scalar.pattern:
        try:
            if not compile_pattern(scalar.pattern).search(value):
                errors.append(
                    ValidationError(
                        validator="pattern",
                        message=f"{scalar.name} has an invalid format.",
                    )
                )
        except re.error:
            errors.append(
                ValidationError(
                    validator="pattern", message=f"{scalar.name} has an invalid format."
                )
            )
    if scalar.reserved_words:
        fold = scalar.reserved_words_case_insensitive
        candidate = value.lower() if fold else value
        for reserved_word in scalar.reserved_words:
            word = reserved_word.lower() if fold else reserved_word
            if candidate == word or (scalar.reserved_words_match_partial and word in candidate):
                errors.append(
                    ValidationError(
                        validator="reservedWord",
                        message=f"{scalar.name} contains a reserved word.",
                    )
                )
                break

    # The scalar core checks the same pattern and lengths again, so it runs
    # only when the constraints above pass: one failing value, one error.
    if not errors and (scalar.has_custom_validate or registry.has(scalar.name)):
        scalar_fn = registry.get(scalar.name)
        if scalar_fn is not None:
            custom_errors = scalar_fn(value) or []
            errors.extend(custom_errors)

    return errors


def _validate_int_constraints(scalar: ScalarDef, value: Any) -> list[ValidationError]:
    parsed = _to_number(value)
    if parsed is None or not float(parsed).is_integer():
        return [ValidationError(validator="type", message=f"{scalar.name} must be a number.")]
    errors: list[ValidationError] = []
    if scalar.minimum is not None and parsed < scalar.minimum:
        errors.append(
            ValidationError(
                validator="min", message=f"{scalar.name} must be at least {scalar.minimum}."
            )
        )
    if scalar.maximum is not None and parsed > scalar.maximum:
        errors.append(
            ValidationError(
                validator="max", message=f"{scalar.name} must be at most {scalar.maximum}."
            )
        )
    return errors


def _validate_float_constraints(scalar: ScalarDef, value: Any) -> list[ValidationError]:
    parsed = _to_number(value)
    if parsed is None:
        return [ValidationError(validator="type", message=f"{scalar.name} must be a number.")]
    errors: list[ValidationError] = []
    if scalar.minimum is not None and parsed < scalar.minimum:
        errors.append(
            ValidationError(
                validator="min", message=f"{scalar.name} must be at least {scalar.minimum}."
            )
        )
    if scalar.maximum is not None and parsed > scalar.maximum:
        errors.append(
            ValidationError(
                validator="max", message=f"{scalar.name} must be at most {scalar.maximum}."
            )
        )
    return errors


def _validate_type_scalar_value(
    scalar: ScalarDef, value: Any, required: bool
) -> list[ValidationError]:
    if value is None:
        return (
            [ValidationError(validator="required", message=f"{scalar.name} is required.")]
            if required
            else []
        )
    if not isinstance(value, dict):
        return [ValidationError(validator="type", message=f"{scalar.name} must be an object.")]
    return []


def _validate_bytes_scalar_value(
    scalar: ScalarDef, value: Any, required: bool
) -> list[ValidationError]:
    if value is None:
        return (
            [ValidationError(validator="required", message=f"{scalar.name} is required.")]
            if required
            else []
        )
    if isinstance(value, (str, bytes, bytearray, memoryview)):
        return []
    return [ValidationError(validator="type", message=f"{scalar.name} must be bytes.")]


def _is_json_value(value: Any, ancestors: set[int]) -> bool:
    if value is None or isinstance(value, (str, bool, int)):
        return True
    if isinstance(value, float):
        return math.isfinite(value)
    if not isinstance(value, (list, dict)) or id(value) in ancestors:
        return False
    ancestors.add(id(value))
    try:
        if isinstance(value, list):
            return all(_is_json_value(item, ancestors) for item in value)
        return all(
            isinstance(key, str) and _is_json_value(item, ancestors)
            for key, item in value.items()
        )
    finally:
        ancestors.discard(id(value))


def _validate_any_json_value(
    scalar: ScalarDef, value: Any, required: bool
) -> list[ValidationError]:
    """Validate a value of an any-JSON scalar (``ScalarDef.is_any_json``).

    A dict, a list, a string (JSON text or not), a number and a bool are all
    values, so no type, length or pattern check applies and the string-typed
    validator registry is not consulted. None is a missing value. A value no
    JSON document can carry (a set, a tuple, NaN, a non-string key, a cycle)
    is "type".
    """
    if value is None:
        return (
            [ValidationError(validator="required", message=f"{scalar.name} is required.")]
            if required
            else []
        )
    if not _is_json_value(value, set()):
        return [ValidationError(validator="type", message=f"{scalar.name} must be a JSON value.")]
    return []


def _validate_structured_json_value(
    scalar: ScalarDef,
    shape: str,
    value: Any,
    required: bool,
    registry: ScalarValidatorRegistry,
) -> list[ValidationError]:
    """Validate a value, other than a string, of a JSON object or array scalar
    (``ScalarDef.structured_json_type``).

    The dict or list is the value every generated type holds, so a value of
    another JSON type, or one no JSON document can carry, is "type". The dict
    or list goes to the scalar validator registry as its JSON text, the form
    the scalar core reads, so the core checks what it holds (a string map's
    values, a vector's numbers). A string is the value's JSON text and gets the
    String primitive's checks, as before. None is a missing value.
    """
    if value is None:
        return (
            [ValidationError(validator="required", message=f"{scalar.name} is required.")]
            if required
            else []
        )
    if json_shape_of(value) != shape or not _is_json_value(value, set()):
        return [
            ValidationError(validator="type", message=f"{scalar.name} must be a JSON {shape}.")
        ]
    scalar_fn = registry.get(scalar.name)
    if scalar_fn is None:
        return []
    return list(scalar_fn(json.dumps(value, separators=(",", ":"))) or [])


def _validate_scalar_value(
    scalar: ScalarDef,
    value: Any,
    required: bool,
    registry: ScalarValidatorRegistry,
) -> list[ValidationError]:
    if scalar.is_any_json():
        return _validate_any_json_value(scalar, value, required)
    shape = scalar.structured_json_type()
    if shape and not isinstance(value, str):
        return _validate_structured_json_value(scalar, shape, value, required, registry)
    if shape and value == "":
        # An empty string is no JSON text: a missing value, which the scalar
        # core is not asked about.
        return (
            [ValidationError(validator="required", message=f"{scalar.name} is required.")]
            if required
            else []
        )
    if scalar.primitive == "Int":
        return _validate_int_constraints(scalar, value)
    if scalar.primitive == "Float":
        return _validate_float_constraints(scalar, value)
    if scalar.primitive == "Type":
        return _validate_type_scalar_value(scalar, value, required)
    if scalar.primitive == "Bytes":
        return _validate_bytes_scalar_value(scalar, value, required)
    return _validate_string_constraints(scalar, value, required, registry)


def _validate_field_level_string_constraints(
    field: FieldDef, value: str
) -> list[ValidationError]:
    out: list[ValidationError] = []
    if field.validate_min_length is not None and len(value) < field.validate_min_length:
        out.append(
            ValidationError(
                validator="minLength",
                message=f"{field.name} must be at least {field.validate_min_length} characters.",
            )
        )
    if field.validate_max_length is not None and len(value) > field.validate_max_length:
        out.append(
            ValidationError(
                validator="maxLength",
                message=f"{field.name} must be at most {field.validate_max_length} characters.",
            )
        )
    if field.validate_pattern:
        try:
            if not compile_pattern(field.validate_pattern).search(value):
                out.append(
                    ValidationError(
                        validator="pattern",
                        message=f"{field.name} has an invalid format.",
                    )
                )
        except re.error:
            out.append(
                ValidationError(
                    validator="pattern", message=f"{field.name} has an invalid format."
                )
            )
    return out


def _validate_field_level_numeric_constraints(
    field: FieldDef, value: float
) -> list[ValidationError]:
    out: list[ValidationError] = []
    if field.validate_min is not None and value < field.validate_min:
        out.append(
            ValidationError(
                validator="min",
                message=f"{field.name} must be at least {field.validate_min}.",
            )
        )
    if field.validate_max is not None and value > field.validate_max:
        out.append(
            ValidationError(
                validator="max",
                message=f"{field.name} must be at most {field.validate_max}.",
            )
        )
    return out


def _builtin_type_error(field: FieldDef, value: Any) -> ValidationError | None:
    """The "type" error for a builtin field value of the wrong JSON type, or None.

    The IR's string, number and boolean are checked, and so are the GraphQL
    names the JSON Schema reader gives them; any other name is not. The
    field's own constraints are checked only on a value that passes.
    """
    name = field.type_ref.name
    if name in ("string", "String", "ID"):
        if isinstance(value, str):
            return None
        return ValidationError(validator="type", message="expected a string")
    if name in ("number", "Float"):
        if _to_number(value) is not None:
            return None
        return ValidationError(validator="type", message="expected a number")
    if name == "Int":
        parsed = _to_number(value)
        if parsed is not None and parsed.is_integer():
            return None
        return ValidationError(validator="type", message="expected an integer")
    if name in ("boolean", "Boolean"):
        if isinstance(value, bool):
            return None
        return ValidationError(validator="type", message="expected a boolean")
    return None


def _has_field_level_constraints(field: FieldDef) -> bool:
    return (
        field.validate_min is not None
        or field.validate_max is not None
        or field.validate_min_length is not None
        or field.validate_max_length is not None
        or field.validate_pattern != ""
        or field.validate_precision is not None
        or field.validate_dimensions is not None
    )


def _apply_field_level_constraints(field: FieldDef, value: Any) -> list[ValidationError]:
    digits = _validate_field_digits(field, value)
    if isinstance(value, str):
        return _validate_field_level_string_constraints(field, value) + digits
    numeric = _to_number(value)
    if numeric is not None:
        return _validate_field_level_numeric_constraints(field, numeric) + digits
    return digits


_DECIMAL_TEXT = re.compile(r"[+-]?([0-9]+)(?:\.([0-9]+))?", re.ASCII)


def _validate_field_digits(field: FieldDef, value: Any) -> list[ValidationError]:
    """A field's digit rules (D84) on one value.

    A Generic.Decimal's canonical form holds at most precision less scale
    digits before the point, without leading zeros ("precision"), and at
    most scale after it, without trailing zeros ("scale"); an
    Embedding.Vector, the JSON array or the one its JSON text holds, has
    exactly dimensions numbers ("dimensions"). A value of another shape is
    the scalar's to report, and is not counted.
    """
    out: list[ValidationError] = []
    if field.validate_precision is not None and isinstance(value, str):
        m = _DECIMAL_TEXT.fullmatch(value.strip())
        if m is not None:
            scale = field.validate_scale or 0
            integer_digits = field.validate_precision - scale
            if len(m.group(1).lstrip("0")) > integer_digits:
                out.append(
                    ValidationError(
                        validator="precision",
                        message=f"{field.name} must have at most {integer_digits} digits before the decimal point.",
                    )
                )
            if len((m.group(2) or "").rstrip("0")) > scale:
                out.append(
                    ValidationError(
                        validator="scale",
                        message=f"{field.name} must have at most {scale} digits after the decimal point.",
                    )
                )
    if field.validate_dimensions is not None:
        vector = value
        if isinstance(vector, str) and vector != "":
            try:
                vector = json.loads(vector)
            except ValueError:
                vector = None
        if isinstance(vector, list) and len(vector) != field.validate_dimensions:
            out.append(
                ValidationError(
                    validator="dimensions",
                    message=f"{field.name} must have exactly {field.validate_dimensions} dimensions.",
                )
            )
    return out


def _validate_single_field(
    schema: Schema,
    field: FieldDef,
    key: str,
    value: Any,
    errors: ValidationErrors,
    registry: ScalarValidatorRegistry,
) -> None:
    kind = _resolve_ref_kind(schema, field.type_ref.name)

    if kind == "scalar":
        scalar = schema.scalars.get(field.type_ref.name)
        if scalar is None:
            return
        field_errors = _validate_scalar_value(scalar, value, field.required, registry)
        if field.rich_text is not None and not field_errors:
            field_errors = [
                ValidationError(validator="richText", message=message)
                for message in rich_text_messages(check_rich_text(value, field.rich_text))
            ]
        if _has_field_level_constraints(field):
            field_errors.extend(_apply_field_level_constraints(field, value))
        _set_field_errors(errors, key, field_errors)
        return

    if kind == "enum":
        field_errors = _validate_enum_value(schema, field.type_ref.name, value, field.validate_in)
        _set_field_errors(errors, key, field_errors)
        return

    if kind in ("type", "input"):
        _validate_object_value(schema, field, kind, key, value, errors, registry)
        return

    # builtin
    type_error = _builtin_type_error(field, value)
    if type_error is not None:
        _set_field_errors(errors, key, [type_error])
        return
    if (
        field.required
        and field.type_ref.name in ("String", "ID")
        and isinstance(value, str)
        and value == ""
    ):
        append_field_error(
            errors,
            key,
            ValidationError(validator="required", message=f"{field.type_ref.name} is required."),
        )
        return
    if _has_field_level_constraints(field):
        field_errors = _apply_field_level_constraints(field, value)
        _set_field_errors(errors, key, field_errors)


def _validate_array_element(
    schema: Schema,
    field: FieldDef,
    kind: str,
    element_key: str,
    element: Any,
    errors: ValidationErrors,
    registry: ScalarValidatorRegistry,
) -> None:
    """Validate one element of a T[] or T[][] field at ``element_key``.

    A list element is never null, in a required list and an optional one
    alike, and the field's own constraints (length, pattern, bounds) apply
    to each element.
    """
    if element is None:
        append_field_error(
            errors,
            element_key,
            ValidationError(validator="required", message=f"{field.type_ref.name} is required."),
        )
        return
    if kind == "scalar":
        scalar = schema.scalars.get(field.type_ref.name)
        if scalar is None:
            return
        element_errors = _validate_scalar_value(scalar, element, field.required, registry)
        if _has_field_level_constraints(field):
            element_errors.extend(_apply_field_level_constraints(field, element))
        _set_field_errors(errors, element_key, element_errors)
        return
    if kind == "builtin":
        type_error = _builtin_type_error(field, element)
        if type_error is not None:
            _set_field_errors(errors, element_key, [type_error])
        elif _has_field_level_constraints(field):
            _set_field_errors(errors, element_key, _apply_field_level_constraints(field, element))
        return
    if kind == "enum":
        element_errors = _validate_enum_value(schema, field.type_ref.name, element)
        _set_field_errors(errors, element_key, element_errors)
        return
    if kind in ("type", "input"):
        _validate_object_value(schema, field, kind, element_key, element, errors, registry)


def _validate_object_value(
    schema: Schema,
    field: FieldDef,
    kind: str,
    key: str,
    value: Any,
    errors: ValidationErrors,
    registry: ScalarValidatorRegistry,
) -> None:
    """Validate a value of an object-typed field, or one list element, at ``key``.

    An object's field errors nest under ``key``; any other JSON value is
    "type".
    """
    if not _is_object(value):
        append_field_error(
            errors, key, ValidationError(validator="type", message="expected an object")
        )
        return
    defs = schema.types if kind == "type" else schema.inputs
    nested = defs.get(field.type_ref.name)
    if nested is not None:
        _add_nested_errors(errors, key, _validate_type_def(schema, nested, value, registry))


def _validate_array_field(
    schema: Schema,
    field: FieldDef,
    key: str,
    value: Any,
    errors: ValidationErrors,
    registry: ScalarValidatorRegistry,
) -> None:
    if not isinstance(value, list):
        return
    kind = _resolve_ref_kind(schema, field.type_ref.name)
    if not field.type_ref.is_array_of_arrays:
        for index, element in enumerate(value):
            _validate_array_element(
                schema, field, kind, f"{key}[{index}]", element, errors, registry
            )
        return
    # A list of lists: an inner list is never null and may be empty; every
    # innermost element is validated as a T[] element is. A null inner list
    # is "required" and any other value "type", at key[i].
    for index, row in enumerate(value):
        row_key = f"{key}[{index}]"
        if row is None:
            append_field_error(
                errors,
                row_key,
                ValidationError(validator="required", message="required field"),
            )
            continue
        if not isinstance(row, list):
            append_field_error(
                errors,
                row_key,
                ValidationError(validator="type", message="expected an array"),
            )
            continue
        for inner_index, element in enumerate(row):
            _validate_array_element(
                schema, field, kind, f"{row_key}[{inner_index}]", element, errors, registry
            )


def _validate_variant_value(
    schema: Schema,
    type_def: TypeDef,
    union: UnionDef,
    key: str,
    data: dict[str, Any],
    value: Any,
    errors: ValidationErrors,
    registry: ScalarValidatorRegistry,
) -> None:
    """Validate the value of a field of a variant union (D149) at ``key`` as
    the member its sibling names, as every generated validator does.

    "variant" while the sibling, ``union.by``'s field of ``type_def``,
    holds no string the union's arms map; "type" for a value that is no
    object; and otherwise the member's errors under ``key``.
    """
    by_key = union.by
    for sibling in type_def.fields:
        if sibling.name == union.by:
            by_key = sibling.json_key or sibling.name
    by = data.get(by_key)
    member = union.arms.get(by) if isinstance(by, str) else None
    if member is None:
        append_field_error(
            errors,
            key,
            ValidationError(validator="variant", message=f"holds a value its {by_key} names no member for"),
        )
        return
    if not _is_object(value):
        append_field_error(
            errors, key, ValidationError(validator="type", message="expected an object")
        )
        return
    nested = schema.types.get(member)
    if nested is not None:
        _add_nested_errors(errors, key, _validate_type_def(schema, nested, value, registry))


def _validate_field(
    schema: Schema,
    type_def: TypeDef,
    field: FieldDef,
    data: dict[str, Any],
    errors: ValidationErrors,
    registry: ScalarValidatorRegistry,
) -> None:
    key = field.json_key or field.name
    has_key = key in data
    value = data.get(key)

    if not has_key or value is None:
        if field.required:
            append_field_error(
                errors,
                key,
                ValidationError(validator="required", message=f"{field.name} is required."),
            )
        return

    union = schema.unions.get(field.type_ref.name)
    if union is not None and union.by and not field.type_ref.is_array:
        _validate_variant_value(schema, type_def, union, key, data, value, errors, registry)
        return

    if field.type_ref.is_array:
        # A required list means present, not non-empty: [] is a value, and
        # non-emptiness is declared with listMin. A present value that is not
        # a list is of the wrong JSON type, required or optional.
        if not isinstance(value, list):
            append_field_error(
                errors, key, ValidationError(validator="type", message="expected an array")
            )
            return
        if field.validate_list_min is not None and len(value) < field.validate_list_min:
            append_field_error(
                errors,
                key,
                ValidationError(
                    validator="listMin",
                    message=f"{field.name} must have at least {field.validate_list_min} items.",
                ),
            )
        if field.validate_list_max is not None and len(value) > field.validate_list_max:
            append_field_error(
                errors,
                key,
                ValidationError(
                    validator="listMax",
                    message=f"{field.name} must have at most {field.validate_list_max} items.",
                ),
            )
        _validate_array_field(schema, field, key, value, errors, registry)
        return

    _validate_single_field(schema, field, key, value, errors, registry)


def _validate_type_def(
    schema: Schema,
    type_def: TypeDef,
    data: dict[str, Any],
    registry: ScalarValidatorRegistry,
) -> ValidationErrors:
    errors = new_validation_errors()
    for field in type_def.fields:
        _validate_field(schema, type_def, field, data, errors, registry)
    _validate_checks(type_def, data, errors)
    return errors


def _validate_checks(type_def: TypeDef, data: dict[str, Any], errors: ValidationErrors) -> None:
    """Judge data by the type's @check declarations.

    A check is judged once each field it reads holds by itself. It names the
    fields, and data and errors have their keys.
    """
    if not type_def.checks:
        return
    names = {(field.json_key or field.name): field.name for field in type_def.fields}
    keys = {name: key for key, name in names.items()}
    values = {names[key]: value for key, value in data.items() if key in names}
    failed = [names.get(key, key) for key in (re.split(r"[.\[]", path, maxsplit=1)[0] for path in errors)]
    for refused in refused_checks(type_def.checks, values, failed):
        append_field_error(
            errors,
            keys.get(refused.field, refused.field),
            ValidationError(validator=refused.validator, message=refused.message),
        )


def validate_type_errors(
    schema: SchemaInput,
    type_name: str,
    data: Any,
    options: ValidationOptions | None = None,
) -> ValidationErrors:
    """Validate ``data`` against ``schema.types[type_name]``; returns a (possibly empty)
    :data:`ValidationErrors`.
    """
    resolved = resolve_schema(schema)
    type_def = resolved.types.get(type_name)
    if type_def is None:
        return new_validation_errors()
    registry = _resolve_registry(options)
    return _validate_type_def(resolved, type_def, _to_object(data), registry)


def validate_input_errors(
    schema: SchemaInput,
    input_name: str,
    data: Any,
    options: ValidationOptions | None = None,
) -> ValidationErrors:
    """Validate ``data`` against ``schema.inputs[input_name]``."""
    resolved = resolve_schema(schema)
    type_def = resolved.inputs.get(input_name)
    if type_def is None:
        return new_validation_errors()
    registry = _resolve_registry(options)
    return _validate_type_def(resolved, type_def, _to_object(data), registry)


__all__ = [
    "ValidationOptions",
    "validate_type_errors",
    "validate_input_errors",
]
