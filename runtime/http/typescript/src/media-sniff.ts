/*
Zero-dependency magic-byte media sniffer and header-only image dimension
reader (#933, D154). Works on Node.js, Bun, and Cloudflare Workers with no
native addons or external dependencies.
*/

/** Pixel dimensions parsed from an image header without decoding pixels. */
export interface ImageDimensions {
  readonly width: number;
  readonly height: number;
}

/** Default maximum pixel count (25 MP) for decompression-bomb protection. */
export const DEFAULT_MAX_IMAGE_PIXELS = 25_000_000;

/** Leading bytes captured for magic-byte sniffing and header dimension checks. */
export const SNIFF_HEADER_BYTES = 65_536;

const BLOCKED_ACTIVE_OR_EXEC = new Set([
  'application/x-elf',
  'application/vnd.microsoft.portable-executable',
  'application/x-mach-binary',
  'application/x-executable',
  'text/html',
  'text/javascript',
  'application/javascript',
]);

function startsWithBytes(buf: Uint8Array, sig: readonly number[], offset = 0): boolean {
  if (buf.length < offset + sig.length) return false;
  for (let i = 0; i < sig.length; i++) {
    if (buf[offset + i] !== sig[i]) return false;
  }
  return true;
}

function asciiAt(buf: Uint8Array, offset: number, length: number): string {
  if (buf.length < offset + length) return '';
  let out = '';
  for (let i = 0; i < length; i++) out += String.fromCharCode(buf[offset + i]!);
  return out;
}

function readU16BE(buf: Uint8Array, o: number): number {
  return (buf[o]! << 8) | buf[o + 1]!;
}

function readU16LE(buf: Uint8Array, o: number): number {
  return buf[o]! | (buf[o + 1]! << 8);
}

function readU24LE(buf: Uint8Array, o: number): number {
  return buf[o]! | (buf[o + 1]! << 8) | (buf[o + 2]! << 16);
}

function readU32BE(buf: Uint8Array, o: number): number {
  return ((buf[o]! << 24) | (buf[o + 1]! << 16) | (buf[o + 2]! << 8) | buf[o + 3]!) >>> 0;
}

function readU32LE(buf: Uint8Array, o: number): number {
  return (buf[o]! | (buf[o + 1]! << 8) | (buf[o + 2]! << 16) | (buf[o + 3]! << 24)) >>> 0;
}

function readI32LE(buf: Uint8Array, o: number): number {
  return buf[o]! | (buf[o + 1]! << 8) | (buf[o + 2]! << 16) | (buf[o + 3]! << 24);
}

/** Whether bytes contain valid UTF-8 text (allowing a partial trailing char on truncated prefixes). */
function isPlainUtf8Text(buf: Uint8Array): boolean {
  if (buf.length === 0) return true;
  // Trim up to 3 trailing bytes if the prefix may have split a multibyte sequence.
  let end = buf.length;
  if (end >= 1024) {
    for (let k = 1; k <= 3 && end - k >= 0; k++) {
      const b = buf[end - k]!;
      if ((b & 0xc0) !== 0x80) {
        if ((b & 0x80) !== 0) end -= k;
        break;
      }
    }
  }
  const slice = buf.subarray(0, end);
  for (let i = 0; i < slice.length; i++) {
    const b = slice[i]!;
    if (b === 0) return false;
    if (b < 0x20 && b !== 0x09 && b !== 0x0a && b !== 0x0b && b !== 0x0c && b !== 0x0d && b !== 0x1b) {
      return false;
    }
  }
  try {
    new TextDecoder('utf-8', { fatal: true }).decode(slice);
    return true;
  } catch {
    return false;
  }
}

/** Sniffs ISO-BMFF ftyp box brands (AVIF, HEIC, MOV, MP4, M4A). */
function sniffIsoBmff(buf: Uint8Array): string | null {
  if (buf.length < 12 || asciiAt(buf, 4, 4) !== 'ftyp') return null;
  const boxSize = readU32BE(buf, 0);
  const limit = boxSize >= 12 ? Math.min(buf.length, boxSize) : Math.min(buf.length, 64);
  const brands: string[] = [asciiAt(buf, 8, 4)];
  for (let off = 16; off + 4 <= limit; off += 4) {
    brands.push(asciiAt(buf, off, 4));
  }
  if (brands.some(b => b === 'avif' || b === 'avis')) return 'image/avif';
  if (brands.some(b => b === 'heic' || b === 'heix' || b === 'hevc' || b === 'mif1' || b === 'msf1')) return 'image/heic';
  const major = brands[0]!;
  if (major === 'qt  ') return 'video/quicktime';
  if (major === 'M4A ') return 'audio/mp4';
  if (brands.some(b => b === 'isom' || b === 'iso2' || b === 'mp41' || b === 'mp42' || b === 'avc1' || b === 'M4V ' || b === 'dash' || b === 'f4v ' || b === '3gp4' || b === '3gp5' || b === '3gp6' || b === 'mp71')) {
    return 'video/mp4';
  }
  return 'video/mp4';
}

/** Sniffs Office Open XML subtype inside a ZIP header prefix. */
function sniffZip(buf: Uint8Array): string {
  const sample = new TextDecoder('latin1').decode(buf.subarray(0, Math.min(buf.length, 4096)));
  if (sample.includes('word/')) return 'application/vnd.openxmlformats-officedocument.wordprocessingml.document';
  if (sample.includes('xl/')) return 'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet';
  if (sample.includes('ppt/')) return 'application/vnd.openxmlformats-officedocument.presentationml.presentation';
  return 'application/zip';
}

/** Sniffs active HTML/SVG/XML signatures from leading UTF-8 text. */
function sniffMarkup(buf: Uint8Array): string | null {
  let start = 0;
  if (buf.length >= 3 && buf[0] === 0xef && buf[1] === 0xbb && buf[2] === 0xbf) start = 3;
  while (start < buf.length && (buf[start] === 0x20 || buf[start] === 0x09 || buf[start] === 0x0a || buf[start] === 0x0d)) {
    start++;
  }
  if (start >= buf.length || buf[start] !== 0x3c) return null; // '<'
  const head = new TextDecoder('latin1').decode(buf.subarray(start, Math.min(buf.length, start + 2048))).toLowerCase();
  const htmlPrefixes = [
    '<!doctype html',
    '<html',
    '<head',
    '<body',
    '<script',
    '<iframe',
    '<object',
    '<embed',
    '<style',
    '<title',
    '<meta',
    '<link',
    '<div',
    '<form',
    '<a ',
    '<img ',
  ];
  if (htmlPrefixes.some(p => head.startsWith(p))) return 'text/html';
  if (head.startsWith('<svg')) return 'image/svg+xml';
  if (head.startsWith('<?xml')) {
    if (head.includes('<svg')) return 'image/svg+xml';
    if (head.includes('<!doctype html') || head.includes('<html') || head.includes('<script')) return 'text/html';
    return 'application/xml';
  }
  return null;
}

/**
 * Sniffs the media type of a file from its leading bytes without external
 * dependencies (#933). Explicitly identifies executables and HTML/SVG markup
 * so spoofed uploads cannot pass as images or documents.
 */
export function sniffMediaType(bytes: Uint8Array): string {
  if (bytes.length === 0) return 'application/octet-stream';

  // 1. Executables and scripts.
  if (startsWithBytes(bytes, [0x7f, 0x45, 0x4c, 0x46])) return 'application/x-elf';
  if (startsWithBytes(bytes, [0xfe, 0xed, 0xfa, 0xce]) || startsWithBytes(bytes, [0xce, 0xfa, 0xed, 0xfe]) || startsWithBytes(bytes, [0xfe, 0xed, 0xfa, 0xcf]) || startsWithBytes(bytes, [0xcf, 0xfa, 0xed, 0xfe]) || startsWithBytes(bytes, [0xbe, 0xba, 0xfe, 0xca])) {
    return 'application/x-mach-binary';
  }
  if (startsWithBytes(bytes, [0xca, 0xfe, 0xba, 0xbe]) && bytes.length >= 8 && readU32BE(bytes, 4) < 32) {
    return 'application/x-mach-binary';
  }
  if (startsWithBytes(bytes, [0x4d, 0x5a]) && bytes.length >= 4) {
    if (bytes.length >= 64) {
      const peOff = readU32LE(bytes, 60);
      if (peOff + 4 <= bytes.length && asciiAt(bytes, peOff, 4) === 'PE\0\0') {
        return 'application/vnd.microsoft.portable-executable';
      }
    }
    if (!isPlainUtf8Text(bytes)) return 'application/vnd.microsoft.portable-executable';
  }
  if (startsWithBytes(bytes, [0x23, 0x21])) return 'application/x-executable'; // #!

  // 2. Images.
  if (startsWithBytes(bytes, [0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a])) return 'image/png';
  if (startsWithBytes(bytes, [0xff, 0xd8, 0xff])) return 'image/jpeg';
  if (asciiAt(bytes, 0, 6) === 'GIF87a' || asciiAt(bytes, 0, 6) === 'GIF89a') return 'image/gif';
  if (bytes.length >= 12 && asciiAt(bytes, 0, 4) === 'RIFF' && asciiAt(bytes, 8, 4) === 'WEBP') return 'image/webp';
  if (startsWithBytes(bytes, [0x49, 0x49, 0x2a, 0x00]) || startsWithBytes(bytes, [0x4d, 0x4d, 0x00, 0x2a])) return 'image/tiff';
  if (startsWithBytes(bytes, [0x00, 0x00, 0x01, 0x00])) return 'image/x-icon';
  if (bytes.length >= 18 && startsWithBytes(bytes, [0x42, 0x4d])) {
    const dib = readU32LE(bytes, 14);
    if (dib === 12 || dib === 40 || dib === 52 || dib === 56 || dib === 108 || dib === 124) return 'image/bmp';
  }
  if (bytes.length >= 3 && bytes[0] === 0x50 && (bytes[1] === 0x32 || bytes[1] === 0x35) && (bytes[2] === 0x0a || bytes[2] === 0x0d || bytes[2] === 0x20 || bytes[2] === 0x09)) {
    return 'image/x-portable-graymap';
  }

  // 3. ISO-BMFF containers (AVIF, HEIC, MP4, MOV, M4A).
  const isobmff = sniffIsoBmff(bytes);
  if (isobmff) return isobmff;

  // 4. Audio and video containers.
  if (bytes.length >= 12 && asciiAt(bytes, 0, 4) === 'RIFF' && asciiAt(bytes, 8, 4) === 'WAVE') return 'audio/wav';
  if (asciiAt(bytes, 0, 4) === 'OggS') return 'audio/ogg';
  if (asciiAt(bytes, 0, 4) === 'fLaC') return 'audio/flac';
  if (asciiAt(bytes, 0, 3) === 'ID3' || (bytes.length >= 2 && bytes[0] === 0xff && (bytes[1] === 0xfb || bytes[1] === 0xf3 || bytes[1] === 0xf2 || bytes[1] === 0xfa || bytes[1] === 0xe3 || bytes[1] === 0xe2))) {
    return 'audio/mpeg';
  }
  if (startsWithBytes(bytes, [0x1a, 0x45, 0xdf, 0xa3])) {
    const sample = new TextDecoder('latin1').decode(bytes.subarray(0, Math.min(bytes.length, 4096))).toLowerCase();
    return sample.includes('webm') ? 'video/webm' : 'video/x-matroska';
  }

  // 5. Documents and archives.
  if (asciiAt(bytes, 0, 5) === '%PDF-') return 'application/pdf';
  if (startsWithBytes(bytes, [0x50, 0x4b, 0x03, 0x04]) || startsWithBytes(bytes, [0x50, 0x4b, 0x05, 0x06]) || startsWithBytes(bytes, [0x50, 0x4b, 0x07, 0x08])) {
    return sniffZip(bytes);
  }
  if (startsWithBytes(bytes, [0x1f, 0x8b])) return 'application/gzip';

  // 6. Markup (HTML, SVG, XML).
  const markup = sniffMarkup(bytes);
  if (markup) return markup;

  // 7. Plain UTF-8 text.
  if (isPlainUtf8Text(bytes)) return 'text/plain';

  return 'application/octet-stream';
}

/** Decodes numeric character references so obfuscated SVG script vectors are still caught. */
function decodeHtmlNumericEntities(text: string): string {
  return text
    .replace(/&#x([0-9a-f]+);?/giu, (_, hex: string) => {
      const code = Number.parseInt(hex, 16);
      return Number.isFinite(code) && code > 0 && code <= 0x10ffff ? String.fromCodePoint(code) : '';
    })
    .replace(/&#([0-9]+);?/gu, (_, dec: string) => {
      const code = Number.parseInt(dec, 10);
      return Number.isFinite(code) && code > 0 && code <= 0x10ffff ? String.fromCodePoint(code) : '';
    });
}

/** Reports whether an SVG payload contains scripts, event handlers, or active content (#933). */
export function hasSvgActiveContent(bytes: Uint8Array): boolean {
  const raw = new TextDecoder('utf-8', { fatal: false }).decode(bytes);
  const normalized = decodeHtmlNumericEntities(raw).toLowerCase();
  if (/<script[\s/>]/u.test(normalized)) return true;
  if (/\son[a-z]+\s*=/u.test(normalized)) return true;
  if (/javascript\s*:|vbscript\s*:|data\s*:\s*text\/html/u.test(normalized.replace(/[\s\u0000-\u001f]+/gu, match => (match.includes(' ') ? ' ' : '')))) return true;
  if (/<(foreignobject|iframe|embed|object)[\s/>]/u.test(normalized)) return true;
  return false;
}

/** Reports whether a sniffed media type is active markup or an executable signature. */
export function isBlockedMediaType(mediaType: string): boolean {
  return BLOCKED_ACTIVE_OR_EXEC.has(mediaType.toLowerCase());
}

/**
 * Checks whether sniffed bytes match both the declared mediaType and the
 * table's allowed mediaTypes (#933). Refuses executables and active HTML/SVG
 * disguised under image/* or document types.
 */
export function isSniffedMediaTypeCompatible(declared: string, sniffed: string, allowed: readonly string[] | undefined): boolean {
  const decl = declared.toLowerCase();
  const sn = sniffed.toLowerCase();

  // Blocked executable/HTML signatures are refused unless explicitly declared
  // and explicitly listed by exact type in allowed.
  if (BLOCKED_ACTIVE_OR_EXEC.has(sn)) {
    if (decl !== sn) return false;
    if (allowed && allowed.length > 0) {
      return allowed.some(entry => entry.toLowerCase() === sn);
    }
    return false;
  }

  // Exact match.
  if (decl === sn) return true;

  // Safe format aliases.
  if (sn === 'text/plain') {
    if (decl === 'text/markdown' || decl === 'text/csv' || decl === 'text/calendar' || decl === 'application/json' || decl === 'application/xml') {
      return true;
    }
    // Generic text/* (other than html/javascript, which are blocked above).
    if (decl.startsWith('text/') && decl !== 'text/html' && decl !== 'text/javascript') return true;
  }
  if (sn === 'application/xml' && (decl === 'text/xml' || decl === 'application/xml')) return true;
  if (sn === 'application/zip' && (decl.startsWith('application/vnd.openxmlformats-officedocument.') || decl.startsWith('application/vnd.oasis.opendocument.') || decl === 'application/epub+zip')) {
    return true;
  }
  if ((sn === 'video/mp4' || sn === 'video/quicktime' || sn === 'audio/mp4') && (decl === 'video/mp4' || decl === 'video/quicktime' || decl === 'audio/mp4')) {
    return true;
  }
  if (sn === 'audio/ogg' && (decl === 'video/ogg' || decl === 'application/ogg')) return true;
  if (sn === 'audio/wav' && (decl === 'audio/x-wav' || decl === 'audio/wave')) return true;
  if (sn === 'image/jpeg' && decl === 'image/jpg') return true;
  if (sn === 'video/webm' && decl === 'audio/webm') return true;

  return false;
}

/**
 * Parses pixel dimensions strictly from image header bytes without decoding
 * pixels (#933), preventing decompression-bomb OOMs before any image decoder
 * runs. Covers PNG, JPEG, GIF, WebP (VP8/VP8L/VP8X), and BMP.
 */
export function readImageDimensions(bytes: Uint8Array): ImageDimensions | null {
  // PNG: 8-byte sig + 4-byte length + "IHDR" + 4-byte width + 4-byte height.
  if (bytes.length >= 24 && startsWithBytes(bytes, [0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]) && asciiAt(bytes, 12, 4) === 'IHDR') {
    const width = readU32BE(bytes, 16);
    const height = readU32BE(bytes, 20);
    return width > 0 && height > 0 ? { width, height } : null;
  }

  // GIF: GIF87a / GIF89a + u16le width + u16le height.
  if (bytes.length >= 10 && (asciiAt(bytes, 0, 6) === 'GIF87a' || asciiAt(bytes, 0, 6) === 'GIF89a')) {
    const width = readU16LE(bytes, 6);
    const height = readU16LE(bytes, 8);
    return width > 0 && height > 0 ? { width, height } : null;
  }

  // WebP: RIFF....WEBP + VP8 / VP8L / VP8X.
  if (bytes.length >= 30 && asciiAt(bytes, 0, 4) === 'RIFF' && asciiAt(bytes, 8, 4) === 'WEBP') {
    const chunk = asciiAt(bytes, 12, 4);
    if (chunk === 'VP8 ' && bytes[23] === 0x9d && bytes[24] === 0x01 && bytes[25] === 0x2a) {
      const width = readU16LE(bytes, 26) & 0x3fff;
      const height = readU16LE(bytes, 28) & 0x3fff;
      return width > 0 && height > 0 ? { width, height } : null;
    }
    if (chunk === 'VP8L' && bytes[20] === 0x2f) {
      const bits = readU32LE(bytes, 21);
      const width = (bits & 0x3fff) + 1;
      const height = ((bits >> 14) & 0x3fff) + 1;
      return width > 0 && height > 0 ? { width, height } : null;
    }
    if (chunk === 'VP8X') {
      const width = readU24LE(bytes, 24) + 1;
      const height = readU24LE(bytes, 27) + 1;
      return width > 0 && height > 0 ? { width, height } : null;
    }
  }

  // BMP: BM + DIB header at offset 14.
  if (bytes.length >= 26 && startsWithBytes(bytes, [0x42, 0x4d])) {
    const dib = readU32LE(bytes, 14);
    if (dib >= 40) {
      const width = Math.abs(readI32LE(bytes, 18));
      const height = Math.abs(readI32LE(bytes, 22));
      return width > 0 && height > 0 ? { width, height } : null;
    }
    if (dib === 12) {
      const width = readU16LE(bytes, 18);
      const height = readU16LE(bytes, 20);
      return width > 0 && height > 0 ? { width, height } : null;
    }
  }

  // JPEG: walk markers from SOI (FF D8) until SOF0..SOF15.
  if (bytes.length >= 4 && bytes[0] === 0xff && bytes[1] === 0xd8) {
    let i = 2;
    while (i + 1 < bytes.length) {
      if (bytes[i] !== 0xff) {
        i++;
        continue;
      }
      while (i < bytes.length && bytes[i] === 0xff) i++;
      if (i >= bytes.length) break;
      const marker = bytes[i++]!;
      if (marker === 0xd9 || marker === 0xda) break; // EOI / SOS
      if (marker === 0x01 || (marker >= 0xd0 && marker <= 0xd8)) continue; // standalone
      if (i + 2 > bytes.length) break;
      const segLen = readU16BE(bytes, i);
      if (segLen < 2) break;
      // SOF markers: C0-C3, C5-C7, C9-CB, CD-CF.
      const isSof =
        (marker >= 0xc0 && marker <= 0xc3) ||
        (marker >= 0xc5 && marker <= 0xc7) ||
        (marker >= 0xc9 && marker <= 0xcb) ||
        (marker >= 0xcd && marker <= 0xcf);
      if (isSof) {
        if (i + 7 > bytes.length) break;
        const height = readU16BE(bytes, i + 3);
        const width = readU16BE(bytes, i + 5);
        return width > 0 && height > 0 ? { width, height } : null;
      }
      i += segLen;
    }
  }

  return null;
}
