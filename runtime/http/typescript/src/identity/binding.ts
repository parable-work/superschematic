import { originProblem } from './config.js';
import type { FieldErrors } from './errors.js';
import type { HeaderSource } from './token.js';

/** The most origins an API key may bind to. */
export const API_KEY_MAX_ALLOWED_ORIGINS = 100;
/** The most IP addresses or CIDRs an API key may bind to. */
export const API_KEY_MAX_ALLOWED_ADDRESSES = 100;

interface ParsedIp {
  readonly family: 4 | 6;
  readonly bytes: Uint8Array;
}

interface ParsedAddressRule {
  readonly ip: ParsedIp;
  readonly bits: number;
}

/** Validates an optional allowedOrigins list, recording field errors and returning a deduplicated list. */
export function checkAllowedOrigins(f: FieldErrors, origins: readonly string[] | null): string[] | null {
  if (origins === null) return null;
  if (origins.length === 0) {
    f.add('allowedOrigins', 'listMin', 'allowedOrigins must contain at least 1 items');
    return null;
  }
  if (origins.length > API_KEY_MAX_ALLOWED_ORIGINS) {
    f.add('allowedOrigins', 'listMax', `allowedOrigins must contain at most ${API_KEY_MAX_ALLOWED_ORIGINS} items`);
    return null;
  }
  const out: string[] = [];
  const seen = new Set<string>();
  for (const origin of origins) {
    const problem = originProblem(origin);
    if (problem !== undefined) {
      f.add('allowedOrigins', 'origin', `allowedOrigins contains an invalid origin: ${problem}`);
      return null;
    }
    if (!seen.has(origin)) {
      seen.add(origin);
      out.push(origin);
    }
  }
  return out;
}

/** Validates an optional allowedAddresses list of IPv4/IPv6 addresses or CIDRs. */
export function checkAllowedAddresses(f: FieldErrors, addresses: readonly string[] | null): string[] | null {
  if (addresses === null) return null;
  if (addresses.length === 0) {
    f.add('allowedAddresses', 'listMin', 'allowedAddresses must contain at least 1 items');
    return null;
  }
  if (addresses.length > API_KEY_MAX_ALLOWED_ADDRESSES) {
    f.add('allowedAddresses', 'listMax', `allowedAddresses must contain at most ${API_KEY_MAX_ALLOWED_ADDRESSES} items`);
    return null;
  }
  const out: string[] = [];
  const seen = new Set<string>();
  for (const entry of addresses) {
    const problem = addressProblem(entry);
    if (problem !== undefined) {
      f.add('allowedAddresses', 'address', `allowedAddresses contains an invalid address: ${problem}`);
      return null;
    }
    if (!seen.has(entry)) {
      seen.add(entry);
      out.push(entry);
    }
  }
  return out;
}

/** Returns an error message when raw is not a valid IPv4/IPv6 address or CIDR prefix. */
export function addressProblem(raw: string): string | undefined {
  if (raw === '' || raw.trim() !== raw) return `${JSON.stringify(raw)} is not an IP address or CIDR`;
  if (parseAllowedAddress(raw) === undefined) {
    return raw.includes('/') ? `${JSON.stringify(raw)} is not a valid CIDR` : `${JSON.stringify(raw)} is not a valid IP address`;
  }
  return undefined;
}

/** Parses a strict IPv4 address (no leading zeros, no port, no whitespace). */
function parseIpv4(raw: string): Uint8Array | undefined {
  const parts = raw.split('.');
  if (parts.length !== 4) return undefined;
  const bytes = new Uint8Array(4);
  for (let i = 0; i < 4; i++) {
    const part = parts[i]!;
    if (!/^(0|[1-9]\d{0,2})$/u.test(part)) return undefined;
    const value = Number(part);
    if (value > 255) return undefined;
    bytes[i] = value;
  }
  return bytes;
}

/** Parses a strict IPv6 address (RFC 4291, optional embedded IPv4, no zone/brackets/port). */
function parseIpv6(raw: string): Uint8Array | undefined {
  if (raw === '' || raw.includes('%') || raw.includes('[') || raw.includes(']')) return undefined;
  let headStr: string;
  let tailStr: string | undefined;
  const doubleColon = raw.indexOf('::');
  if (doubleColon >= 0) {
    if (raw.indexOf('::', doubleColon + 2) >= 0) return undefined;
    headStr = raw.slice(0, doubleColon);
    tailStr = raw.slice(doubleColon + 2);
  } else {
    headStr = raw;
  }

  const parseSide = (side: string, allowIpv4Tail: boolean): number[] | undefined => {
    if (side === '') return [];
    const parts = side.split(':');
    const groups: number[] = [];
    for (let i = 0; i < parts.length; i++) {
      const part = parts[i]!;
      if (allowIpv4Tail && i === parts.length - 1 && part.includes('.')) {
        const v4 = parseIpv4(part);
        if (!v4) return undefined;
        groups.push((v4[0]! << 8) | v4[1]!, (v4[2]! << 8) | v4[3]!);
        continue;
      }
      if (!/^[0-9a-fA-F]{1,4}$/u.test(part)) return undefined;
      groups.push(Number.parseInt(part, 16));
    }
    return groups;
  };

  const head = parseSide(headStr, tailStr === undefined);
  if (!head) return undefined;
  const tail = tailStr === undefined ? undefined : parseSide(tailStr, true);
  if (tailStr !== undefined && !tail) return undefined;

  let groups: number[];
  if (tail === undefined) {
    if (head.length !== 8) return undefined;
    groups = head;
  } else {
    const missing = 8 - head.length - tail.length;
    if (missing < 1) return undefined;
    groups = [...head, ...new Array<number>(missing).fill(0), ...tail];
  }

  const bytes = new Uint8Array(16);
  for (let i = 0; i < 8; i++) {
    const g = groups[i]!;
    bytes[i * 2] = (g >> 8) & 0xff;
    bytes[i * 2 + 1] = g & 0xff;
  }
  return bytes;
}

function parseIpAddress(raw: string): ParsedIp | undefined {
  if (raw === '' || raw.trim() !== raw) return undefined;
  if (raw.includes(':')) {
    const v6 = parseIpv6(raw);
    return v6 ? { family: 6, bytes: v6 } : undefined;
  }
  const v4 = parseIpv4(raw);
  return v4 ? { family: 4, bytes: v4 } : undefined;
}

function parseAllowedAddress(raw: string): ParsedAddressRule | undefined {
  const slash = raw.indexOf('/');
  if (slash < 0) {
    const ip = parseIpAddress(raw);
    return ip ? { ip, bits: ip.family === 4 ? 32 : 128 } : undefined;
  }
  if (raw.indexOf('/', slash + 1) >= 0) return undefined;
  const addrPart = raw.slice(0, slash);
  const bitsPart = raw.slice(slash + 1);
  if (!/^(0|[1-9]\d{0,2})$/u.test(bitsPart)) return undefined;
  const ip = parseIpAddress(addrPart);
  if (!ip) return undefined;
  const bits = Number(bitsPart);
  const maxBits = ip.family === 4 ? 32 : 128;
  if (bits < 0 || bits > maxBits) return undefined;
  return { ip, bits };
}

function isIpv4Mapped(ip: ParsedIp): boolean {
  if (ip.family !== 6) return false;
  for (let i = 0; i < 10; i++) {
    if (ip.bytes[i] !== 0) return false;
  }
  return ip.bytes[10] === 0xff && ip.bytes[11] === 0xff;
}

function unmapIp(ip: ParsedIp): ParsedIp {
  if (!isIpv4Mapped(ip)) return ip;
  return { family: 4, bytes: ip.bytes.slice(12, 16) };
}

function mapIpv4To6(ip: ParsedIp): ParsedIp {
  const bytes = new Uint8Array(16);
  bytes[10] = 0xff;
  bytes[11] = 0xff;
  bytes.set(ip.bytes, 12);
  return { family: 6, bytes };
}

function prefixMatches(addr: Uint8Array, rule: Uint8Array, bits: number): boolean {
  const fullBytes = Math.floor(bits / 8);
  for (let i = 0; i < fullBytes; i++) {
    if (addr[i] !== rule[i]) return false;
  }
  const rem = bits % 8;
  if (rem === 0) return true;
  const mask = (0xff << (8 - rem)) & 0xff;
  return (addr[fullBytes]! & mask) === (rule[fullBytes]! & mask);
}

/** Whether requestOrigin matches one of allowed (always true when allowed is null or empty). */
export function originMatches(requestOrigin: string, allowed: readonly string[] | null): boolean {
  if (!allowed || allowed.length === 0) return true;
  if (requestOrigin === '') return false;
  return allowed.includes(requestOrigin);
}

/** Whether clientIp matches one of the allowed IP addresses or CIDRs. */
export function addressMatches(clientIp: string, allowed: readonly string[] | null): boolean {
  if (!allowed || allowed.length === 0) return true;
  const trimmed = clientIp.trim();
  if (trimmed === '') return false;
  const addr = parseIpAddress(trimmed);
  if (!addr) return false;
  const unmapped = unmapIp(addr);
  for (const entry of allowed) {
    const rule = parseAllowedAddress(entry);
    if (!rule) continue;
    if (addr.family === rule.ip.family && prefixMatches(addr.bytes, rule.ip.bytes, rule.bits)) return true;
    if (unmapped.family === rule.ip.family && prefixMatches(unmapped.bytes, rule.ip.bytes, rule.bits)) return true;
    if (addr.family === 4 && isIpv4Mapped(rule.ip) && rule.bits >= 96) {
      if (prefixMatches(mapIpv4To6(addr).bytes, rule.ip.bytes, rule.bits)) return true;
    }
    if (entry.indexOf('/') < 0) {
      const unmappedRule = unmapIp(rule.ip);
      if (unmapped.family === unmappedRule.family && prefixMatches(unmapped.bytes, unmappedRule.bytes, unmapped.family === 4 ? 32 : 128)) {
        return true;
      }
    }
  }
  return false;
}

function firstHeader(headers: HeaderSource, name: string): string {
  if (headers instanceof Headers) {
    const value = headers.get(name);
    return value ?? '';
  }
  for (const [key, value] of headers) {
    if (key.toLowerCase() === name) return value;
  }
  return '';
}

/** Reads the first client IP from forwarding headers (X-Forwarded-For, X-Real-IP). */
export function clientIpFromHeaders(headers: HeaderSource): string {
  const forwarded = firstHeader(headers, 'x-forwarded-for');
  if (forwarded !== '') {
    const first = forwarded.split(',')[0]?.trim() ?? '';
    if (first !== '') return first;
  }
  return firstHeader(headers, 'x-real-ip').trim();
}
