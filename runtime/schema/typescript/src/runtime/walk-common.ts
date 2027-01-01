import type { FieldDef, Schema, TypeDef, TypeRef } from './validation/types';

export type RefKind = 'scalar' | 'enum' | 'type' | 'input' | 'builtin';

// Explicit definitions win in this order. An unresolved name follows
// the same primitive handling as a built-in reference in each walker.
export function resolveRefKind(schema: Schema, ref: TypeRef): RefKind {
  if (schema.scalars?.[ref.name]) return 'scalar';
  if (schema.enums?.[ref.name]) return 'enum';
  if (schema.types?.[ref.name]) return 'type';
  if (schema.inputs?.[ref.name]) return 'input';
  return 'builtin';
}

// Resolve a field once, including for lists of lists. Only declared
// object or input references have a nested field order to follow.
export function nestedType(schema: Schema, ref: TypeRef): TypeDef | undefined {
  switch (resolveRefKind(schema, ref)) {
    case 'type':
      return schema.types?.[ref.name];
    case 'input':
      return schema.inputs?.[ref.name];
    default:
      return undefined;
  }
}

export function fieldKey(field: FieldDef): string {
  return field.jsonKey || field.name;
}

export function isObject(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}
