/*
Canonical JSON: one text for one value, whatever order its object members
came in, in the profiles the runtimes hash and bind.

canonicalJson is the ECMAScript profile: what JSON.stringify writes, with
every object's members sorted by their UTF-16 code units. MCP
confirmations, approval parameter hashes, deploy pins and subscription
result hashes use it, as the Go runtime's canonicaljson.JS and the Rust
runtime's mcp::canonical_json do; runtime/http/rust/tests/testdata/mcp/
confirm_vectors.json and the paramsHash cases of runtime/http/testdata/
agents_parity.json hold all three to it.

fieldJson is the typed field profile for sealed payloads and blind
indexes. It sorts by UTF-8 bytes, preserving ECMAScript strings (including
raw line and paragraph separators) and double formatting.

The audit chain's profile, which an entry's stored hash is over, sorts by
UTF-8 bytes and writes numbers in fixed notation; it is audit.ts's
canonicalJson, with auditNumber below for its numbers.
*/

/**
 * value as JSON with every object's keys sorted by UTF-16 code units and
 * its undefined members left out: one text for one value, whatever order a
 * client wrote it in. A value with a toJSON method, such as a Date, is
 * written as what that returns, as JSON.stringify writes it.
 */
export function canonicalJson(value: unknown): string {
  return write(value, 'js');
}

/** The canonical JSON of a typed encrypted field. An exact bigint keeps all its digits. */
export function fieldJson(value: unknown): string {
  return write(value, 'field');
}

const textEncoder = new TextEncoder();

export function compareUtf8Bytes(a: string, b: string): number {
  const ab = textEncoder.encode(a);
  const bb = textEncoder.encode(b);
  const len = Math.min(ab.length, bb.length);
  for (let i = 0; i < len; i++) {
    if (ab[i]! !== bb[i]!) return ab[i]! - bb[i]!;
  }
  return ab.length - bb.length;
}

function write(value: unknown, profile: 'js' | 'field'): string {
  if (profile === 'field') {
    if (typeof value === 'number' && !Number.isFinite(value)) throw new RangeError('canonicalJson: non-finite number');
    if (typeof value === 'bigint') return value.toString();
    if (value instanceof Date) return JSON.stringify(value.toISOString());
    if (value === undefined || typeof value === 'function' || typeof value === 'symbol') {
      throw new TypeError(`canonicalJson: unsupported value of type ${typeof value}`);
    }
  }
  if (value !== null && typeof value === 'object' && typeof (value as { toJSON?: unknown }).toJSON === 'function') {
    return write((value as { toJSON: () => unknown }).toJSON(), profile);
  }
  if (Array.isArray(value)) return `[${value.map(item => (item === undefined ? 'null' : write(item, profile))).join(',')}]`;
  if (value !== null && typeof value === 'object') {
    const record = value as Record<string, unknown>;
    const members = Object.keys(record)
      .filter(key => record[key] !== undefined)
      .sort(profile === 'field' ? compareUtf8Bytes : undefined)
      .map(key => `${JSON.stringify(key)}:${write(record[key], profile)}`);
    return `{${members.join(',')}}`;
  }
  return JSON.stringify(value) ?? 'null';
}

/**
 * A finite number as the audit profile writes it, which the Go and Rust
 * audit writers write too: an integer of at most 2^53 - 1 as its digits,
 * any other number as the shortest digits that read back as it, never in
 * exponent form (1e21 is 1000000000000000000000, 1e-7 is 0.0000001).
 */
export function auditNumber(value: number): string {
  if (value === 0) return '0';
  const text = String(value);
  const exponent = /^(-?)(\d)(?:\.(\d+))?e([+-]\d+)$/.exec(text);
  if (exponent === null) return text;
  const [, sign, first, rest = '', power] = exponent;
  const digits = first! + rest;
  const point = Number(power) + 1;
  if (point >= digits.length) return sign + digits + '0'.repeat(point - digits.length);
  if (point <= 0) return `${sign}0.${'0'.repeat(-point)}${digits}`;
  return `${sign}${digits.slice(0, point)}.${digits.slice(point)}`;
}
