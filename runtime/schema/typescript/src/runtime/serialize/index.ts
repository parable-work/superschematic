/**
 * Schema-aware serialization. Produces a sanitized object (typeToMap /
 * inputToMap) or canonical JSON (marshalType / marshalInput) honouring schema
 * field order.
 *
 * Semantics:
 *   - Unknown fields are dropped in lenient mode; reported as
 *     {validator: "unknown_field"} when opts.strict.
 *   - Nil/missing arrays become `[]` in JSON output (not `null`).
 *   - opts.maskSecrets composes with the mask package to zero @secret fields
 *     before serializing.
 *   - JSON keys are emitted in TypeDef declaration order so output is
 *     byte-stable across calls.
 */

import {
  addFieldError,
  addNestedErrors,
  hasErrors,
  newValidationErrors,
  type ValidationErrors,
} from 'superscalar/validation';
import type { FieldDef, Schema, SchemaInput, TypeDef } from '../validation/types';
import { resolveSchema } from '../validation/validate';
import { maskInput, maskType } from '../mask';
import { fieldKey, isObject, nestedType } from '../walk-common';

export interface SerializeOptions {
  strict?: boolean;
  maskSecrets?: boolean;
}

export interface SerializeResult {
  data: Record<string, unknown>;
  errors: ValidationErrors;
}

export interface MarshalResult {
  json: string;
  errors: ValidationErrors;
}

interface Ctx {
  schema: Schema;
  strict: boolean;
  maskSecrets: boolean;
}

function ctxFromOptions(schema: Schema, options?: SerializeOptions): Ctx {
  return {
    schema,
    strict: options?.strict === true,
    maskSecrets: options?.maskSecrets === true,
  };
}

function unknownTypeError(name: string, kind: 'type' | 'input'): SerializeResult {
  const errs = newValidationErrors();
  addFieldError(errs, '', 'type', `unknown ${kind} "${name}"`);
  return { data: {}, errors: errs };
}

export function typeToMap(
  schema: SchemaInput,
  typeName: string,
  data: Record<string, unknown> | null | undefined,
  options?: SerializeOptions
): SerializeResult {
  const resolved = resolveSchema(schema);
  const td = resolved.types ? resolved.types[typeName] : undefined;
  if (!td) return unknownTypeError(typeName, 'type');
  return serialize(ctxFromOptions(resolved, options), td, data ?? {}, 'type', typeName);
}

export function inputToMap(
  schema: SchemaInput,
  inputName: string,
  data: Record<string, unknown> | null | undefined,
  options?: SerializeOptions
): SerializeResult {
  const resolved = resolveSchema(schema);
  const td = resolved.inputs ? resolved.inputs[inputName] : undefined;
  if (!td) return unknownTypeError(inputName, 'input');
  return serialize(ctxFromOptions(resolved, options), td, data ?? {}, 'input', inputName);
}

export function marshalType(
  schema: SchemaInput,
  typeName: string,
  data: Record<string, unknown> | null | undefined,
  options?: SerializeOptions
): MarshalResult {
  const resolved = resolveSchema(schema);
  const td = resolved.types ? resolved.types[typeName] : undefined;
  if (!td) {
    const errs = newValidationErrors();
    addFieldError(errs, '', 'type', `unknown type "${typeName}"`);
    return { json: '', errors: errs };
  }
  return marshal(ctxFromOptions(resolved, options), td, data ?? {}, 'type', typeName);
}

export function marshalInput(
  schema: SchemaInput,
  inputName: string,
  data: Record<string, unknown> | null | undefined,
  options?: SerializeOptions
): MarshalResult {
  const resolved = resolveSchema(schema);
  const td = resolved.inputs ? resolved.inputs[inputName] : undefined;
  if (!td) {
    const errs = newValidationErrors();
    addFieldError(errs, '', 'type', `unknown input "${inputName}"`);
    return { json: '', errors: errs };
  }
  return marshal(ctxFromOptions(resolved, options), td, data ?? {}, 'input', inputName);
}

function serialize(
  ctx: Ctx,
  td: TypeDef,
  data: Record<string, unknown>,
  kind: 'type' | 'input',
  name: string
): SerializeResult {
  const errors = newValidationErrors();
  const src = applyMask(ctx, data, kind, name);
  const out = walkTypeDef(ctx, td, src, errors);
  return { data: out, errors };
}

function marshal(
  ctx: Ctx,
  td: TypeDef,
  data: Record<string, unknown>,
  kind: 'type' | 'input',
  name: string
): MarshalResult {
  const { data: sanitized, errors } = serialize(ctx, td, data, kind, name);
  if (hasErrors(errors)) {
    return { json: '', errors };
  }
  try {
    const json = writeObject(ctx, td, sanitized);
    return { json, errors };
  } catch (err) {
    addFieldError(errors, '', 'json', err instanceof Error ? err.message : String(err));
    return { json: '', errors };
  }
}

function applyMask(
  ctx: Ctx,
  data: Record<string, unknown>,
  kind: 'type' | 'input',
  name: string
): Record<string, unknown> {
  if (!ctx.maskSecrets) return data;
  const masked = kind === 'input' ? maskInput(ctx.schema, name, data) : maskType(ctx.schema, name, data);
  return masked ?? data;
}

function walkTypeDef(
  ctx: Ctx,
  td: TypeDef,
  data: Record<string, unknown>,
  errors: ValidationErrors
): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  const known = new Set<string>();
  for (const field of td.fields) {
    const key = fieldKey(field);
    known.add(key);
    if (!Object.prototype.hasOwnProperty.call(data, key)) continue;
    out[key] = walkField(ctx, field, data[key], errors, key);
  }
  // A type that is @allowUnknownFields accepts the keys it does not declare,
  // in strict mode too, and the output holds only its own (D87).
  if (ctx.strict && !td.allowUnknownFields) {
    for (const k of Object.keys(data)) {
      if (known.has(k)) continue;
      addFieldError(errors, k, 'unknown_field', 'unknown field');
    }
  }
  return out;
}

function walkField(
  ctx: Ctx,
  field: FieldDef,
  value: unknown,
  errors: ValidationErrors,
  path: string
): unknown {
  if (value === null || value === undefined) {
    return field.typeRef.isArray ? [] : null;
  }
  const nested = nestedType(ctx.schema, field.typeRef);

  if (field.typeRef.isArray) {
    if (!Array.isArray(value)) return value;
    if (field.typeRef.isArrayOfArrays) {
      // T[][]: walk the elements of every inner list, at path[i][j].
      return value.map((inner, i) =>
        Array.isArray(inner) ? walkElems(ctx, nested, inner, errors, `${path}[${i}]`) : inner
      );
    }
    return walkElems(ctx, nested, value, errors, path);
  }

  return walkElem(ctx, nested, value, errors, path);
}

function walkElems(
  ctx: Ctx,
  nested: TypeDef | undefined,
  elems: unknown[],
  errors: ValidationErrors,
  path: string
): unknown[] {
  const out: unknown[] = new Array(elems.length);
  for (let i = 0; i < elems.length; i += 1) {
    const elemPath = `${path}[${i}]`;
    out[i] = walkElem(ctx, nested, elems[i], errors, elemPath);
  }
  return out;
}

function walkElem(
  ctx: Ctx,
  nested: TypeDef | undefined,
  value: unknown,
  errors: ValidationErrors,
  path: string
): unknown {
  if (value === null || value === undefined) return null;
  if (!nested || !isObject(value)) return value;
  const nestedErrors = newValidationErrors();
  const result = walkTypeDef(ctx, nested, value, nestedErrors);
  if (hasErrors(nestedErrors)) addNestedErrors(errors, path, nestedErrors);
  return result;
}

// writeObject emits JSON with keys in TypeDef declaration order, then any
// remaining keys (shouldn't happen in lenient mode since walkTypeDef drops
// unknown fields, but kept as a defensive fallback).
function writeObject(
  ctx: Ctx,
  td: TypeDef,
  sanitized: Record<string, unknown>
): string {
  const parts: string[] = [];
  const emitted = new Set<string>();
  for (const field of td.fields) {
    const key = fieldKey(field);
    if (!Object.prototype.hasOwnProperty.call(sanitized, key)) continue;
    emitted.add(key);
    parts.push(`${JSON.stringify(key)}:${writeFieldValue(ctx, field, sanitized[key])}`);
  }
  for (const [key, value] of Object.entries(sanitized)) {
    if (emitted.has(key)) continue;
    parts.push(`${JSON.stringify(key)}:${JSON.stringify(value)}`);
  }
  return `{${parts.join(',')}}`;
}

function writeFieldValue(ctx: Ctx, field: FieldDef, value: unknown): string {
  if (value === null || value === undefined) {
    return field.typeRef.isArray ? '[]' : 'null';
  }
  const nested = nestedType(ctx.schema, field.typeRef);
  if (field.typeRef.isArray) {
    if (!Array.isArray(value)) return JSON.stringify(value);
    if (field.typeRef.isArrayOfArrays) {
      // T[][]: write every inner list; a non-list inner value (such as
      // null) is written as it is.
      const rows = value.map(inner => {
        if (!Array.isArray(inner)) return JSON.stringify(inner ?? null);
        const parts = inner.map(elem => writeElemValue(ctx, nested, elem));
        return `[${parts.join(',')}]`;
      });
      return `[${rows.join(',')}]`;
    }
    const parts = value.map(elem => writeElemValue(ctx, nested, elem));
    return `[${parts.join(',')}]`;
  }
  return writeElemValue(ctx, nested, value);
}

function writeElemValue(ctx: Ctx, nested: TypeDef | undefined, value: unknown): string {
  if (value === null || value === undefined) return 'null';
  if (nested && isObject(value)) return writeObject(ctx, nested, value);
  return JSON.stringify(value);
}
