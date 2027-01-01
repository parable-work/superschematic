/**
 * Schema-aware secret masking. Walks the schema and replaces values of fields
 * marked `@secret` with their zero-equivalent (empty string / 0 / false / [] /
 * {}) before the data leaves the server.
 *
 * - Non-secret fields are deep-copied as-is.
 * - Nested types / inputs / arrays are recursed.
 * - Required secrets get a typed zero value; optional secrets get null.
 * - Unknown fields in `data` are preserved on the output.
 */

import type { FieldDef, Schema, SchemaInput, TypeDef } from '../validation/types';
import { resolveSchema } from '../validation/validate';
import { fieldKey, isObject, nestedType, resolveRefKind } from '../walk-common';

export function maskType(
  schema: SchemaInput,
  typeName: string,
  data: Record<string, unknown> | null | undefined
): Record<string, unknown> | null {
  if (data === null || data === undefined) return null;
  const resolved = resolveSchema(schema);
  const td = resolved.types ? resolved.types[typeName] : undefined;
  if (!td) return deepCopyMap(data);
  return maskTypeDef(resolved, td, data);
}

export function maskInput(
  schema: SchemaInput,
  inputName: string,
  data: Record<string, unknown> | null | undefined
): Record<string, unknown> | null {
  if (data === null || data === undefined) return null;
  const resolved = resolveSchema(schema);
  const td = resolved.inputs ? resolved.inputs[inputName] : undefined;
  if (!td) return deepCopyMap(data);
  return maskTypeDef(resolved, td, data);
}

function maskTypeDef(
  schema: Schema,
  td: TypeDef,
  data: Record<string, unknown>
): Record<string, unknown> {
  // Keep input order. Each declared field makes its own copy, or replaces
  // a secret without visiting its contents.
  const masked = { ...data };
  const unknown = new Set(Object.keys(masked));
  for (const field of td.fields) {
    const key = fieldKey(field);
    if (!Object.prototype.hasOwnProperty.call(data, key)) continue;
    const value = unknown.delete(key) ? masked[key] : data[key];
    masked[key] = maskField(schema, field, value);
  }
  for (const key of unknown) masked[key] = deepCopyValue(masked[key]);
  return masked;
}

function maskField(schema: Schema, field: FieldDef, value: unknown): unknown {
  if (value === null || value === undefined) return null;

  if (field.secret) {
    return zeroSecretValue(schema, field);
  }

  const nested = nestedType(schema, field.typeRef);
  if (field.typeRef.isArray) {
    if (!Array.isArray(value)) return deepCopyValue(value);
    if (field.typeRef.isArrayOfArrays) {
      // T[][]: mask the elements of every inner list.
      return value.map(inner =>
        Array.isArray(inner) ? maskArrayField(schema, nested, inner) : deepCopyValue(inner)
      );
    }
    return maskArrayField(schema, nested, value);
  }

  return nested && isObject(value) ? maskTypeDef(schema, nested, value) : deepCopyValue(value);
}

function maskArrayField(schema: Schema, nested: TypeDef | undefined, arr: unknown[]): unknown[] {
  const out: unknown[] = new Array(arr.length);
  for (let i = 0; i < arr.length; i += 1) {
    const elem = arr[i];
    if (elem === null || elem === undefined) {
      out[i] = null;
      continue;
    }
    out[i] = nested && isObject(elem) ? maskTypeDef(schema, nested, elem) : deepCopyValue(elem);
  }
  return out;
}

function zeroSecretValue(schema: Schema, field: FieldDef): unknown {
  if (!field.required) return null;
  if (field.typeRef.isArray) return [];
  const kind = resolveRefKind(schema, field.typeRef);
  switch (kind) {
    case 'type':
    case 'input':
      return {};
    case 'enum':
      return '';
    case 'scalar': {
      const scalar = schema.scalars ? schema.scalars[field.typeRef.name] : undefined;
      return scalar ? zeroForPrimitive(scalar.primitive) : null;
    }
    case 'builtin':
      return zeroForPrimitive(field.typeRef.name);
    default:
      return null;
  }
}

function zeroForPrimitive(name: string): unknown {
  switch (name) {
    case 'String':
    case 'ID':
      return '';
    case 'Int':
      return 0;
    case 'Float':
      return 0;
    case 'Boolean':
      return false;
    default:
      return null;
  }
}

export function deepCopyMap(input: Record<string, unknown>): Record<string, unknown> {
  const out = { ...input };
  for (const key of Object.keys(out)) out[key] = deepCopyValue(out[key]);
  return out;
}

export function deepCopyValue(v: unknown): unknown {
  if (Array.isArray(v)) return v.map(deepCopyValue);
  if (isObject(v)) return deepCopyMap(v);
  return v;
}
