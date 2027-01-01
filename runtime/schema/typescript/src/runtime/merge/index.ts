/**
 * Schema-aware merge for secret fields. When a config form comes back with a
 * secret field zeroed (because the client never received the raw value), those
 * zero values are replaced with the existing stored value before writing.
 * Non-secret fields always take the new value.
 */

import type { Schema, SchemaInput, TypeDef } from '../validation/types';
import { resolveSchema } from '../validation/validate';
import { deepCopyMap, deepCopyValue } from '../mask';
import { fieldKey, isObject, nestedType } from '../walk-common';

export function mergeType(
  schema: SchemaInput,
  typeName: string,
  newData: Record<string, unknown> | null | undefined,
  existingData: Record<string, unknown> | null | undefined
): Record<string, unknown> | null {
  if (newData === null || newData === undefined) return null;
  if (existingData === null || existingData === undefined) return deepCopyMap(newData);
  const resolved = resolveSchema(schema);
  const td = resolved.types ? resolved.types[typeName] : undefined;
  if (!td) return deepCopyMap(newData);
  return mergeTypeDef(resolved, td, newData, existingData);
}

export function mergeInput(
  schema: SchemaInput,
  inputName: string,
  newData: Record<string, unknown> | null | undefined,
  existingData: Record<string, unknown> | null | undefined
): Record<string, unknown> | null {
  if (newData === null || newData === undefined) return null;
  if (existingData === null || existingData === undefined) return deepCopyMap(newData);
  const resolved = resolveSchema(schema);
  const td = resolved.inputs ? resolved.inputs[inputName] : undefined;
  if (!td) return deepCopyMap(newData);
  return mergeTypeDef(resolved, td, newData, existingData);
}

function mergeTypeDef(
  schema: Schema,
  td: TypeDef,
  newData: Record<string, unknown>,
  existingData: Record<string, unknown>
): Record<string, unknown> {
  const merged: Record<string, unknown> = deepCopyMap(newData);
  for (const field of td.fields) {
    const key = fieldKey(field);
    const newExists = Object.prototype.hasOwnProperty.call(newData, key);
    const existingExists = Object.prototype.hasOwnProperty.call(existingData, key);
    const newVal = newData[key];
    const existingVal = existingData[key];

    if (field.secret) {
      if ((!newExists || isZeroValue(newVal)) && existingExists) {
        merged[key] = deepCopyValue(existingVal);
      }
      continue;
    }

    if (!newExists || newVal === null || newVal === undefined) continue;
    if (existingVal === null || existingVal === undefined) continue;

    const nested = nestedType(schema, field.typeRef);
    if (field.typeRef.isArray) {
      if (Array.isArray(newVal) && Array.isArray(existingVal)) {
        merged[key] = field.typeRef.isArrayOfArrays
          ? mergeNestedArrayField(schema, nested, newVal, existingVal)
          : mergeArrayField(schema, nested, newVal, existingVal);
      }
      continue;
    }

    if (nested && isObject(newVal) && isObject(existingVal)) {
      merged[key] = mergeTypeDef(schema, nested, newVal, existingVal);
    }
  }
  return merged;
}

function mergeArrayField(
  schema: Schema,
  nested: TypeDef | undefined,
  newArr: unknown[],
  existingArr: unknown[]
): unknown[] {
  const merged: unknown[] = new Array(newArr.length);
  for (let i = 0; i < newArr.length; i += 1) {
    const newElem = newArr[i];
    if (newElem === null || newElem === undefined) {
      merged[i] = null;
      continue;
    }
    const existingElem = i < existingArr.length ? existingArr[i] : undefined;
    merged[i] = nested && isObject(newElem) && isObject(existingElem)
      ? mergeTypeDef(schema, nested, newElem, existingElem)
      : deepCopyValue(newElem);
  }
  return merged;
}

/**
 * T[][]: merges each new inner list with the existing inner list at the same
 * position, element by element, so secrets inside nested objects survive.
 */
function mergeNestedArrayField(
  schema: Schema,
  nested: TypeDef | undefined,
  newArr: unknown[],
  existingArr: unknown[]
): unknown[] {
  return newArr.map((newInner, i) => {
    const existingInner = i < existingArr.length ? existingArr[i] : undefined;
    if (Array.isArray(newInner) && Array.isArray(existingInner)) {
      return mergeArrayField(schema, nested, newInner, existingInner);
    }
    return deepCopyValue(newInner);
  });
}

function isZeroValue(value: unknown): boolean {
  if (value === null || value === undefined) return true;
  if (typeof value === 'string') return value === '';
  if (typeof value === 'number') return value === 0;
  if (typeof value === 'boolean') return value === false;
  if (Array.isArray(value)) return value.length === 0;
  if (isObject(value)) return Object.keys(value).length === 0;
  return false;
}
