/**
 * The strict schema-file loader: the TypeScript twin of the Go data-form
 * reader (internal/loader/jsonreader over schemafile.DecodeWith). It does
 * what that reader does and no more. It dispatches a JSON payload to its
 * file form, validates it against that form's definition in a meta-schema,
 * decodes it as Go decodes it into the IR types, puts a single definition
 * into a document, drops empty extension entries, and fills in the
 * registry's invocation policy default. The canonical form of the result is
 * byte for byte what `ir.CanonicalJSON` writes for the document Go decodes;
 * runtime/schema/testdata/schema_file_parity.json holds the vectors.
 */

import Ajv2020 from 'ajv/dist/2020.js';
import type { ErrorObject, ValidateFunction } from 'ajv/dist/2020.js';
import type { Document } from '@superschematic/schema-ir/schema-file';
import coreMetaSchema from '@superschematic/schema-ir/schema-file.json';

import {
  JSONNumber,
  decimalDigits,
  formatFloat64,
  isJSONObject,
  parseJSON,
  toPlain,
  wellFormed,
  writeCanonical,
  type JSONNode,
  type JSONObject,
} from './json';
import { readMetaSchema, type FileForm, type MetaSchemaRules, type SchemaNode } from './metaschema';

/** One reason a payload failed to load, at a JSON pointer into it. */
export interface SchemaFileIssue {
  path: string;
  message: string;
}

/** A payload the loader refuses. */
export class SchemaFileError extends Error {
  readonly source: string;
  readonly issues: SchemaFileIssue[];

  constructor(source: string, issues: SchemaFileIssue[]) {
    super(`${source}: ${issues.map((issue) => (issue.path ? `${issue.path}: ${issue.message}` : issue.message)).join('; ')}`);
    this.name = 'SchemaFileError';
    this.source = source;
    this.issues = issues;
  }
}

export interface SchemaFileLoaderOptions {
  /**
   * The meta-schema to load against: the `superschematic json-schema`
   * output of the binary whose registry the schemas are written for, parsed
   * or as JSON text. The default is the core registry's,
   * `@superschematic/schema-ir/schema-file.json`.
   */
  metaSchema?: Record<string, unknown> | string;
}

/** A loaded schema file. */
export interface LoadedSchemaFile {
  /**
   * The document, with plain JavaScript values: an integer past 2^53 is
   * rounded here, and `canonical` holds it exactly.
   */
  document: Document;
  /** The document as Go's ir.CanonicalJSON writes the document Go decodes. */
  canonical: string;
}

const INT64_MIN = -(2n ** 63n);
const INT64_MAX = 2n ** 63n - 1n;
const integerLiteral = /^-?(0|[1-9][0-9]*)$/;

/** Keys whose values Go stores as raw JSON, not decoded into IR types. */
const RAW_SLOTS = new Set(['extensions', 'documents']);

/** The condition of a check, whose keys are fields' names beside its groups'. */
const CHECK_CONDITION = 'CheckCondition';

/** The definitions whose numbers Go keeps digit by digit (ir.CheckOperand). */
const EXACT_NUMBERS = new Set([CHECK_CONDITION, 'CheckTest', 'CheckOperand']);

/** A value Go's decoder refuses after the JSON Schema accepted it. */
class DecodeFailure {
  constructor(readonly issue: SchemaFileIssue) {}
}

/**
 * SchemaFileLoader loads schema files against one meta-schema, compiled
 * once.
 */
export class SchemaFileLoader {
  private readonly rules: MetaSchemaRules;
  private readonly validators = new Map<string, ValidateFunction>();

  constructor(options: SchemaFileLoaderOptions = {}) {
    let metaSchema = options.metaSchema ?? (coreMetaSchema as Record<string, unknown>);
    if (typeof metaSchema === 'string') {
      metaSchema = JSON.parse(metaSchema) as Record<string, unknown>;
    }
    this.rules = readMetaSchema(metaSchema);
    // The Go validator treats format as an annotation and ignores unknown
    // keywords; ajv's strict mode would refuse a decorator's schema that
    // the Go reader accepts.
    const ajv = new Ajv2020({ strict: false, validateFormats: false, allErrors: true });
    ajv.addSchema(metaSchema, this.rules.id);
    const forms = [this.rules.document, this.rules.byDiscriminator.form, ...this.rules.byKind.values()];
    for (const form of forms) {
      const validate = ajv.getSchema(`${this.rules.id}#/$defs/${form.def}`);
      if (!validate) {
        throw new Error(`schema-file meta-schema: cannot compile $defs/${form.def}`);
      }
      this.validators.set(form.def, validate);
    }
  }

  /**
   * load reads one schema file from its JSON text. source names the payload
   * in errors, as a file path or a label. It throws SchemaFileError for a
   * payload the Go reader refuses.
   */
  load(text: string, source = '<input>'): LoadedSchemaFile {
    let tree: JSONNode;
    try {
      tree = parseJSON(text);
    } catch (err) {
      if (err instanceof SyntaxError) {
        throw new SchemaFileError(source, [{ path: '', message: err.message }]);
      }
      throw err;
    }
    // Go reads the payload into a map of float64 values first, so a number
    // past float64 fails anywhere, extension data included.
    const tooLarge = findNonFinite(tree, '');
    if (tooLarge !== undefined) {
      throw new SchemaFileError(source, [{ path: tooLarge, message: 'number is out of the float64 range' }]);
    }
    if (!isJSONObject(tree)) {
      throw new SchemaFileError(source, [{ path: '', message: 'a schema file is a JSON object' }]);
    }
    // Go's decode reads every copy of a repeated key into the same value,
    // so its reader refuses one.
    const repeated = findRepeatedKey(text);
    if (repeated !== undefined) {
      throw new SchemaFileError(source, [{ path: repeated.path, message: `repeated object key ${JSON.stringify(repeated.key)}` }]);
    }

    const form = this.dispatch(tree, source);
    const validate = this.validators.get(form.def) as ValidateFunction;
    if (!validate(toPlain(tree))) {
      throw new SchemaFileError(source, issuesOf(validate.errors ?? []));
    }

    let decoded: JSONObject;
    try {
      decoded = this.decodeDef(tree, form.def, '') as JSONObject;
    } catch (err) {
      if (err instanceof DecodeFailure) {
        throw new SchemaFileError(source, [err.issue]);
      }
      throw err;
    }
    const document = intoDocument(decoded, form);
    expandWorkflowTransitions(document, source);
    dropEmptyExtensionEntries(document);
    this.fillInvocationPolicy(document);
    return { document: toPlain(document) as Document, canonical: writeCanonical(document) };
  }

  /**
   * dispatch picks the file form, in the Go reader's order: a kind naming
   * a single-definition form or a schema kind, then the key that marks the
   * form without a kind, then any document collection key.
   */
  private dispatch(payload: JSONObject, source: string): FileForm {
    const { rules } = this;
    if (payload.has('kind')) {
      const kind = payload.get('kind');
      if (typeof kind !== 'string') {
        throw new SchemaFileError(source, [{ path: '/kind', message: 'the "kind" key must be a string' }]);
      }
      const single = rules.byKind.get(kind);
      if (single) {
        return single;
      }
      if (rules.schemaKinds.has(kind)) {
        return rules.document;
      }
      throw new SchemaFileError(source, [
        {
          path: '/kind',
          message: `unknown kind "${kind}": expected a definition kind (${[...rules.byKind.keys()].join(', ')}) or a schema kind (${[...rules.schemaKinds].join(', ')})`,
        },
      ]);
    }
    if (payload.has(rules.byDiscriminator.key)) {
      return rules.byDiscriminator.form;
    }
    if (rules.collectionKeys.some((key) => payload.has(key))) {
      return rules.document;
    }
    throw new SchemaFileError(source, [
      {
        path: '',
        message: `cannot determine schema file shape: expected a "kind" or "${rules.byDiscriminator.key}" discriminator or a document collection key (${rules.collectionKeys.join(', ')})`,
      },
    ]);
  }

  /**
   * decodeDef decodes an object against a $defs entry as Go's encoding/json
   * decodes it into the IR struct and the struct encodes back: a property
   * that holds its default, the value the Go encoder omits, is dropped,
   * except the invocation policy, which Go keeps once set. A field of a
   * check's condition that maps to a value alone must equal it, and Go
   * writes it so.
   */
  private decodeDef(node: JSONNode, def: string, path: string): JSONNode {
    const schema = this.rules.defs[def] ?? {};
    if (schema.oneOf !== undefined) {
      return this.decode(node, schema, path, def);
    }
    const props = schema.properties ?? {};
    const out: JSONObject = new Map();
    for (const [key, child] of node as JSONObject) {
      const declared = Object.prototype.hasOwnProperty.call(props, key);
      const prop = declared ? props[key] : schema.additionalProperties;
      if (prop === undefined || typeof prop === 'boolean') {
        throw new Error(`schema-file loader: $defs/${def} validated a key it does not declare: ${key}`);
      }
      const at = `${path}/${escapePointer(key)}`;
      if (!declared) {
        const test = this.decode(child, prop, at, def);
        out.set(key, def === CHECK_CONDITION && !isJSONObject(test) ? new Map([['eq', test]]) : test);
        continue;
      }
      const value = RAW_SLOTS.has(key) ? child : this.decode(child, prop, at, def);
      const isPolicy = def === this.rules.policy.def && key === this.rules.policy.key;
      if (!isPolicy && prop.default !== undefined && equalsDefault(value, prop.default)) {
        continue;
      }
      out.set(key, value);
    }
    return out;
  }

  /** decode decodes a value of the definition def against its schema there. */
  private decode(node: JSONNode, schema: SchemaNode, path: string, def: string): JSONNode {
    if (schema.$ref !== undefined) {
      return this.decodeDef(node, schema.$ref.slice('#/$defs/'.length), path);
    }
    if (schema.oneOf !== undefined) {
      // The schemas of a oneOf differ in the JSON type they take.
      const type = isJSONObject(node) ? 'object' : node instanceof JSONNumber ? 'number' : typeof node;
      const one = schema.oneOf.find((s) => s.type === type || (type === 'object' && s.$ref !== undefined));
      return one === undefined ? node : this.decode(node, one, path, def);
    }
    switch (schema.type) {
      case 'object': {
        if (schema.properties) {
          throw new Error(`schema-file meta-schema: an inline object with properties at ${path}`);
        }
        const out: JSONObject = new Map();
        const values = schema.additionalProperties;
        for (const [key, child] of node as JSONObject) {
          const at = `${path}/${escapePointer(key)}`;
          out.set(key, typeof values === 'object' ? this.decode(child, values, at, def) : decodeAny(child));
        }
        return out;
      }
      case 'array':
        return (node as JSONNode[]).map((item, i) => this.decode(item, schema.items as SchemaNode, `${path}/${i}`, def));
      case 'integer':
        return decodeInteger(node as JSONNumber, path);
      case 'number':
        return EXACT_NUMBERS.has(def) ? decodeExact(node as JSONNumber, path) : new JSONNumber(formatFloat64(Number((node as JSONNumber).literal)));
      default:
        return node;
    }
  }

  /**
   * fillInvocationPolicy gives every visible tool of an operation set that
   * omits the policy the registry's default, as the Go reader does. An mcp
   * record elsewhere, or a hidden one, is left as it is.
   */
  private fillInvocationPolicy(document: JSONObject): void {
    const { key, default: value } = this.rules.policy;
    for (const set of children(document.get('operationSets'))) {
      for (const op of children(isJSONObject(set) ? set.get('operations') : undefined)) {
        const mcp = isJSONObject(op) ? op.get('mcp') : undefined;
        if (isJSONObject(mcp) && mcp.get('hidden') === false && !mcp.has(key)) {
          mcp.set(key, value);
        }
      }
    }
  }
}

/**
 * decodeAny decodes a value Go holds as `any`: a number becomes a float64,
 * written back in Go's float form.
 */
function decodeAny(node: JSONNode): JSONNode {
  if (node instanceof JSONNumber) {
    return new JSONNumber(formatFloat64(Number(node.literal)));
  }
  if (Array.isArray(node)) {
    return node.map(decodeAny);
  }
  if (isJSONObject(node)) {
    return new Map([...node].map(([key, value]) => [key, decodeAny(value)]));
  }
  return node;
}

/**
 * decodeInteger decodes into a Go int or int64: an integer literal with no
 * fraction or exponent, within int64. -0 reads as 0.
 */
function decodeInteger(node: JSONNumber, path: string): JSONNumber {
  const literal = node.literal;
  if (integerLiteral.test(literal)) {
    const value = BigInt(literal);
    if (value >= INT64_MIN && value <= INT64_MAX) {
      return new JSONNumber(value.toString());
    }
  }
  throw new DecodeFailure({ path, message: `cannot decode number ${literal} into an integer field` });
}

/** decodeExact decodes a number a check compares with, all its digits kept. */
function decodeExact(node: JSONNumber, path: string): JSONNumber {
  const digits = decimalDigits(node.literal);
  if (digits === undefined) {
    throw new DecodeFailure({ path, message: `${node.literal} is no number` });
  }
  return new JSONNumber(digits);
}

function equalsDefault(value: JSONNode, fallback: unknown): boolean {
  if (value instanceof JSONNumber) {
    return typeof fallback === 'number' && Number(value.literal) === fallback;
  }
  if (Array.isArray(value)) {
    return Array.isArray(fallback) && fallback.length === 0 && value.length === 0;
  }
  if (isJSONObject(value)) {
    return fallback !== null && typeof fallback === 'object' && !Array.isArray(fallback) && Object.keys(fallback).length === 0 && value.size === 0;
  }
  return value === fallback;
}

/**
 * intoDocument puts a single definition into a document, under its name
 * in a map collection or as the one entry of a list, without the kind
 * discriminator, as the Go reader does.
 */
function intoDocument(decoded: JSONObject, form: FileForm): JSONObject {
  if (!form.collection) {
    return decoded;
  }
  decoded.delete('kind');
  const { key, list } = form.collection;
  if (list) {
    return new Map([[key, [decoded]]]);
  }
  const name = decoded.get('name');
  return new Map([[key, new Map([[typeof name === 'string' ? name : '', decoded]])]]);
}

interface TransitionEnd {
  states: string[];
  listed: boolean;
}

function readTransitionEnd(value: JSONNode | undefined): TransitionEnd | undefined {
  if (typeof value === 'string') {
    return { states: [value], listed: false };
  }
  if (Array.isArray(value) && value.every((item): item is string => typeof item === 'string')) {
    return { states: value, listed: true };
  }
  return undefined;
}

function transitionLabel(from: TransitionEnd, to: TransitionEnd): string {
  const side = (end: TransitionEnd): string => (end.listed ? `[${end.states.map((s) => JSON.stringify(s)).join(', ')}]` : JSON.stringify(end.states[0]));
  return `the transition from ${side(from)} to ${side(to)}`;
}

/**
 * expandWorkflowTransitions mirrors Go's ir.ExpandTransitionLists for
 * field-anchored and table-implemented Workflow uses (D109): each transition
 * whose from or to lists states is written out as plain single-state
 * transitions in Cartesian order, skipping self-moves when listed. General
 * @behavior uses without field or implements do not admit transition lists.
 */
function expandWorkflowTransitions(document: JSONObject, source: string): void {
  const types = document.get('types');
  if (!isJSONObject(types)) {
    return;
  }
  for (const [typeName, typeNode] of types) {
    if (!isJSONObject(typeNode)) {
      continue;
    }
    const behaviors = typeNode.get('behaviors');
    if (!Array.isArray(behaviors)) {
      continue;
    }
    for (let bIndex = 0; bIndex < behaviors.length; bIndex += 1) {
      const ref = behaviors[bIndex];
      if (!isJSONObject(ref) || ref.get('name') !== 'Workflow') {
        continue;
      }
      const config = ref.get('config');
      if (!isJSONObject(config)) {
        continue;
      }
      const transitions = config.get('transitions');
      if (!Array.isArray(transitions)) {
        continue;
      }
      const ends: Array<{ from: TransitionEnd; to: TransitionEnd; raw: JSONObject }> = [];
      let short = false;
      let skip = false;
      for (const raw of transitions) {
        if (!isJSONObject(raw)) {
          skip = true;
          break;
        }
        const from = readTransitionEnd(raw.get('from'));
        const to = readTransitionEnd(raw.get('to'));
        if (from === undefined || to === undefined) {
          skip = true;
          break;
        }
        ends.push({ from, to, raw });
        short = short || from.listed || to.listed;
      }
      if (skip || !short) {
        continue;
      }
      const path = `/types/${escapePointer(typeName)}/behaviors/${bIndex}/config/transitions`;
      const field = ref.get('field');
      const allowsShort = (typeof field === 'string' && field !== '') || ref.get('implements') === true;
      if (!allowsShort) {
        throw new SchemaFileError(source, [{ path, message: 'Workflow transition lists require field or implements' }]);
      }
      const made = new Map<string, number>();
      const out: JSONObject[] = [];
      for (let i = 0; i < ends.length; i += 1) {
        const entry = ends[i];
        const label = transitionLabel(entry.from, entry.to);
        for (const [sideName, end] of [
          ['from', entry.from],
          ['to', entry.to],
        ] as const) {
          if (!end.listed) {
            continue;
          }
          if (end.states.length === 0) {
            throw new SchemaFileError(source, [{ path, message: `${label} lists no state in ${sideName}` }]);
          }
          const seen = new Set<string>();
          for (const state of end.states) {
            if (seen.has(state)) {
              throw new SchemaFileError(source, [{ path, message: `${label} lists ${JSON.stringify(state)} twice in ${sideName}` }]);
            }
            seen.add(state);
          }
        }
        let moves = 0;
        for (const from of entry.from.states) {
          for (const to of entry.to.states) {
            if (from === to && (entry.from.listed || entry.to.listed)) {
              continue;
            }
            const key = `${JSON.stringify(from)}\0${JSON.stringify(to)}`;
            const first = made.get(key);
            if (
              first !== undefined &&
              (ends[first].from.listed || ends[first].to.listed || entry.from.listed || entry.to.listed)
            ) {
              const message =
                first === i
                  ? `${label} lists the move from ${JSON.stringify(from)} to ${JSON.stringify(to)} twice`
                  : `the transition from ${JSON.stringify(from)} to ${JSON.stringify(to)} is listed twice: by ${transitionLabel(ends[first].from, ends[first].to)}, and by ${label}`;
              throw new SchemaFileError(source, [{ path, message }]);
            }
            if (!made.has(key)) {
              made.set(key, i);
            }
            const one: JSONObject = new Map(entry.raw);
            one.set('from', from);
            one.set('to', to);
            out.push(one);
            moves += 1;
          }
        }
        if (moves === 0) {
          throw new SchemaFileError(source, [
            { path, message: `${label} makes no move: a state both lists hold moves to the others, and there are none` },
          ]);
        }
      }
      config.set('transitions', out);
    }
  }
}

/**
 * dropEmptyExtensionEntries drops each extension entry that is an empty
 * object, and then an empty extensions object, on the holders the Go
 * reader canonicalizes: the document, its types and their fields, its
 * operation sets and their operations.
 */
function dropEmptyExtensionEntries(document: JSONObject): void {
  const holders: JSONNode[] = [document];
  const types = document.get('types');
  for (const type of isJSONObject(types) ? types.values() : []) {
    holders.push(type, ...children(isJSONObject(type) ? type.get('fields') : undefined));
  }
  for (const set of children(document.get('operationSets'))) {
    holders.push(set, ...children(isJSONObject(set) ? set.get('operations') : undefined));
  }
  for (const holder of holders) {
    if (!isJSONObject(holder)) {
      continue;
    }
    const extensions = holder.get('extensions');
    if (!isJSONObject(extensions)) {
      continue;
    }
    for (const [name, value] of extensions) {
      if (isJSONObject(value) && value.size === 0) {
        extensions.delete(name);
      }
    }
    if (extensions.size === 0) {
      holder.delete('extensions');
    }
  }
}

function children(node: JSONNode | undefined): JSONNode[] {
  return Array.isArray(node) ? node : [];
}

function findNonFinite(node: JSONNode, path: string): string | undefined {
  if (node instanceof JSONNumber) {
    return Number.isFinite(Number(node.literal)) ? undefined : path;
  }
  const entries: [string, JSONNode][] = Array.isArray(node)
    ? node.map((item, i) => [String(i), item])
    : isJSONObject(node)
      ? [...node]
      : [];
  for (const [key, child] of entries) {
    const found = findNonFinite(child, `${path}/${escapePointer(key)}`);
    if (found !== undefined) {
      return found;
    }
  }
  return undefined;
}

/** An open object or array while findRepeatedKey reads the text. */
interface OpenValue {
  path: string;
  /** The keys read so far, for an object. */
  keys?: Set<string>;
  /** The pointer of the member being read, for an object. */
  member: string;
  /** The index of the element being read, for an array. */
  index: number;
}

/**
 * findRepeatedKey returns the first object member whose key an earlier
 * member of the same object has, and its JSON pointer. Keys compare as
 * decoded: `"\u0061"` is `"a"`, and a lone surrogate is U+FFFD, as Go reads
 * it. JSON.parse keeps the last copy of a repeated key and drops the others
 * unseen, so this reads the text, which must be valid JSON.
 */
function findRepeatedKey(text: string): { key: string; path: string } | undefined {
  const open: OpenValue[] = [];
  let atKey = false;
  for (let i = 0; i < text.length; i++) {
    const c = text[i];
    const top = open[open.length - 1];
    if (c === '{' || c === '[') {
      const path = top === undefined ? '' : top.keys ? top.member : `${top.path}/${top.index}`;
      open.push({ path, keys: c === '{' ? new Set() : undefined, member: '', index: 0 });
      atKey = c === '{';
    } else if (c === '}' || c === ']') {
      open.pop();
      atKey = false;
    } else if (c === ',' && top !== undefined) {
      if (top.keys) {
        atKey = true;
      } else {
        top.index += 1;
      }
    } else if (c === '"') {
      let end = i + 1;
      while (end < text.length && text[end] !== '"') {
        end += text[end] === '\\' ? 2 : 1;
      }
      if (atKey && top?.keys) {
        const key = wellFormed(JSON.parse(text.slice(i, end + 1)) as string);
        top.member = `${top.path}/${escapePointer(key)}`;
        if (top.keys.has(key)) {
          return { key, path: top.member };
        }
        top.keys.add(key);
        atKey = false;
      }
      i = end;
    }
  }
  return undefined;
}

function escapePointer(key: string): string {
  return key.replace(/~/g, '~0').replace(/\//g, '~1');
}

// issuesOf turns ajv's errors into issues in a defined order rather than
// ajv's, which follows its compiled code: by instance path, then by
// keyword, then by message, each compared by Unicode code point, as the
// engine ordered the issues it checked with ajv.
function issuesOf(errors: ErrorObject[]): SchemaFileIssue[] {
  return errors
    .map((error) => ({ keyword: error.keyword, issue: toIssue(error) }))
    .sort(
      (a, b) =>
        compareCodePoints(a.issue.path, b.issue.path) || compareCodePoints(a.keyword, b.keyword) || compareCodePoints(a.issue.message, b.issue.message)
    )
    .map(({ issue }) => issue);
}

// compareCodePoints orders two strings by Unicode code point, as their
// UTF-8 bytes order, not by UTF-16 code unit as `<` does.
function compareCodePoints(a: string, b: string): number {
  const left = [...a];
  const right = [...b];
  for (let index = 0; index < left.length && index < right.length; index += 1) {
    const difference = (left[index].codePointAt(0) as number) - (right[index].codePointAt(0) as number);
    if (difference !== 0) {
      return difference;
    }
  }
  return left.length - right.length;
}

function toIssue(error: ErrorObject): SchemaFileIssue {
  let message = error.message ?? 'is invalid';
  if (error.keyword === 'additionalProperties') {
    message = `unknown key "${(error.params as { additionalProperty: string }).additionalProperty}"`;
  } else if (error.keyword === 'enum') {
    message = `must be one of ${(error.params as { allowedValues: unknown[] }).allowedValues.map((value) => JSON.stringify(value)).join(', ')}`;
  }
  return { path: error.instancePath, message };
}

let defaultLoader: SchemaFileLoader | undefined;

/**
 * loadSchemaFile loads one schema file against the core registry's
 * meta-schema, or against options.metaSchema. A loader built once serves
 * many files; construct a SchemaFileLoader to keep one for a deployment's
 * meta-schema.
 */
export function loadSchemaFile(
  text: string,
  options: SchemaFileLoaderOptions & { source?: string } = {}
): LoadedSchemaFile {
  let loader: SchemaFileLoader;
  if (options.metaSchema !== undefined) {
    loader = new SchemaFileLoader({ metaSchema: options.metaSchema });
  } else {
    defaultLoader ??= new SchemaFileLoader();
    loader = defaultLoader;
  }
  return loader.load(text, options.source);
}
