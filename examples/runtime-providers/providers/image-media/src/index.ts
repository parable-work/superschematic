// Reference image FileProcessor (#933, D159) with zero third-party
// dependencies:
// - Pre-decode decompression-bomb check via header dimension inspection.
// - JPEG EXIF Orientation parsing (TIFF tag 0x0112), pixel auto-orientation,
//   and full APP1/APP13/COM metadata stripping (zero EXIF/GPS bytes remain).
// - PNG metadata chunk stripping (eXIf, tEXt, zTXt, iTXt).
// - Standard BlurHash encoding (4x3 DCT components in Base83).
// - Bounded aspect-preserving thumbnail generation.
import { deflateSync, inflateSync } from 'node:zlib';
import {
  DEFAULT_MAX_IMAGE_PIXELS,
  Sha256,
  readImageDimensions,
  sniffMediaType,
} from '@superschematic/http-runtime';
import {
  defineProvider,
  readsMediaType,
  type FileInput,
  type FileProcessor,
  type InspectOptions,
  type MediaMetadata,
  type Preview,
  type PreviewOptions,
  type SanitizeOptions,
  type SanitizeResult,
} from '@superschematic/http-runtime/providers';

const SUPPORTED = ['image/jpeg', 'image/png', 'image/gif', 'image/webp'] as const;

/** Decoded RGBA image buffer (4 bytes per pixel, row-major top-to-bottom). */
export interface RgbaImage {
  readonly width: number;
  readonly height: number;
  readonly data: Uint8Array;
}

// ---- EXIF orientation & JPEG segment helpers ----

function readU16BE(buf: Uint8Array, o: number): number {
  return (buf[o]! << 8) | buf[o + 1]!;
}

function readU16LE(buf: Uint8Array, o: number): number {
  return buf[o]! | (buf[o + 1]! << 8);
}

function readU32BE(buf: Uint8Array, o: number): number {
  return ((buf[o]! << 24) | (buf[o + 1]! << 16) | (buf[o + 2]! << 8) | buf[o + 3]!) >>> 0;
}

function readU32LE(buf: Uint8Array, o: number): number {
  return (buf[o]! | (buf[o + 1]! << 8) | (buf[o + 2]! << 16) | (buf[o + 3]! << 24)) >>> 0;
}

/** Parses TIFF EXIF Orientation tag (0x0112, values 1..8) from JPEG APP1 segment. */
export function readJpegExifOrientation(bytes: Uint8Array): number {
  if (bytes.length < 4 || bytes[0] !== 0xff || bytes[1] !== 0xd8) return 1;
  let i = 2;
  while (i + 3 < bytes.length) {
    if (bytes[i] !== 0xff) break;
    while (i < bytes.length && bytes[i] === 0xff) i++;
    if (i >= bytes.length) break;
    const marker = bytes[i++]!;
    if (marker === 0xd9 || marker === 0xda) break;
    if (marker === 0x01 || (marker >= 0xd0 && marker <= 0xd8)) continue;
    if (i + 2 > bytes.length) break;
    const segLen = readU16BE(bytes, i);
    if (segLen < 2 || i + segLen > bytes.length) break;
    if (marker === 0xe1 && segLen >= 16) {
      const payload = bytes.subarray(i + 2, i + segLen);
      if (
        payload[0] === 0x45 && // E
        payload[1] === 0x78 && // x
        payload[2] === 0x69 && // i
        payload[3] === 0x66 && // f
        payload[4] === 0x00 &&
        payload[5] === 0x00
      ) {
        const tiff = payload.subarray(6);
        if (tiff.length >= 8) {
          const le = tiff[0] === 0x49 && tiff[1] === 0x49; // II
          const be = tiff[0] === 0x4d && tiff[1] === 0x4d; // MM
          if (le || be) {
            const u16 = (off: number) => (le ? readU16LE(tiff, off) : readU16BE(tiff, off));
            const u32 = (off: number) => (le ? readU32LE(tiff, off) : readU32BE(tiff, off));
            const ifd0 = u32(4);
            if (ifd0 + 2 <= tiff.length) {
              const count = u16(ifd0);
              for (let e = 0; e < count; e++) {
                const entry = ifd0 + 2 + e * 12;
                if (entry + 12 > tiff.length) break;
                const tag = u16(entry);
                if (tag === 0x0112) {
                  const val = u16(entry + 8);
                  if (val >= 1 && val <= 8) return val;
                }
              }
            }
          }
        }
      }
    }
    i += segLen;
  }
  return 1;
}

/** Strips all APP1 (EXIF/GPS/XMP), APP12, APP13 (IPTC), and COM markers from a JPEG. */
export function stripJpegMetadataSegments(bytes: Uint8Array): { bytes: Uint8Array; stripped: boolean } {
  return cleanJpeg(bytes) ?? { bytes, stripped: false };
}

// Only confirm a strip after walking the complete stream through EOI.
function cleanJpeg(bytes: Uint8Array): { bytes: Uint8Array; stripped: boolean } | null {
  if (bytes.length < 4 || bytes[0] !== 0xff || bytes[1] !== 0xd8) return null;
  const chunks: Uint8Array[] = [bytes.subarray(0, 2)];
  let i = 2;
  let stripped = false;
  while (i < bytes.length) {
    if (bytes[i] !== 0xff) return null;
    const markerStart = i;
    while (i < bytes.length && bytes[i] === 0xff) i++;
    if (i >= bytes.length) break;
    const marker = bytes[i++]!;
    if (marker === 0xd9) {
      chunks.push(bytes.subarray(markerStart, i));
      return { bytes: concatBytes(chunks), stripped };
    }
    if (marker === 0x01 || (marker >= 0xd0 && marker <= 0xd8)) {
      chunks.push(bytes.subarray(markerStart, i));
      continue;
    }
    if (i + 2 > bytes.length) break;
    const segLen = readU16BE(bytes, i);
    if (segLen < 2 || i + segLen > bytes.length) break;
    // Drop APP1 (EXIF/GPS/XMP), APP12, APP13 (IPTC), and COM (0xFE).
    if (marker === 0xe1 || marker === 0xec || marker === 0xed || marker === 0xfe) {
      stripped = true;
    } else {
      chunks.push(bytes.subarray(markerStart, i + segLen));
    }
    i += segLen;
    if (marker === 0xda) {
      // A scan can be followed by more metadata before the next scan
      // or EOI. Stuffed FF bytes and restart markers are part of the scan.
      const start = i;
      while (i + 1 < bytes.length) {
        if (bytes[i] !== 0xff) {
          i++;
          continue;
        }
        const next = bytes[i + 1]!;
        if (next !== 0 && (next < 0xd0 || next > 0xd7)) break;
        i += 2;
      }
      chunks.push(bytes.subarray(start, i));
    }
  }
  return null;
}

function concatBytes(parts: readonly Uint8Array[]): Uint8Array {
  let total = 0;
  for (const p of parts) total += p.byteLength;
  const out = new Uint8Array(total);
  let off = 0;
  for (const p of parts) {
    out.set(p, off);
    off += p.byteLength;
  }
  return out;
}

// ---- Minimal PNG codec (pure TS + node:zlib) ----

const PNG_SIG = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);

const CRC_TABLE = (() => {
  const table = new Uint32Array(256);
  for (let n = 0; n < 256; n++) {
    let c = n;
    for (let k = 0; k < 8; k++) c = (c & 1) !== 0 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
    table[n] = c >>> 0;
  }
  return table;
})();

function crc32(bytes: Uint8Array): number {
  let c = 0xffffffff;
  for (let i = 0; i < bytes.length; i++) c = CRC_TABLE[(c ^ bytes[i]!) & 0xff]! ^ (c >>> 8);
  return (c ^ 0xffffffff) >>> 0;
}

function pngChunk(type: string, data: Uint8Array): Uint8Array {
  const out = new Uint8Array(12 + data.length);
  const view = new DataView(out.buffer);
  view.setUint32(0, data.length);
  for (let i = 0; i < 4; i++) out[4 + i] = type.charCodeAt(i);
  out.set(data, 8);
  view.setUint32(8 + data.length, crc32(out.subarray(4, 8 + data.length)));
  return out;
}

/** Encodes an RGBA image as a clean PNG with zero metadata chunks. */
export function encodePng(img: RgbaImage): Uint8Array {
  const ihdr = new Uint8Array(13);
  const view = new DataView(ihdr.buffer);
  view.setUint32(0, img.width);
  view.setUint32(4, img.height);
  ihdr[8] = 8; // bit depth
  ihdr[9] = 6; // RGBA
  const raw = new Uint8Array(img.height * (1 + img.width * 4));
  for (let y = 0; y < img.height; y++) {
    const rowOff = y * (1 + img.width * 4);
    raw[rowOff] = 0; // filter None
    raw.set(img.data.subarray(y * img.width * 4, (y + 1) * img.width * 4), rowOff + 1);
  }
  const compressed = new Uint8Array(deflateSync(raw));
  return concatBytes([PNG_SIG, pngChunk('IHDR', ihdr), pngChunk('IDAT', compressed), pngChunk('IEND', new Uint8Array(0))]);
}

function paeth(a: number, b: number, c: number): number {
  const p = a + b - c;
  const pa = Math.abs(p - a);
  const pb = Math.abs(p - b);
  const pc = Math.abs(p - c);
  return pa <= pb && pa <= pc ? a : pb <= pc ? b : c;
}

/** Decodes an 8-bit RGB/RGBA/Grayscale PNG into RGBA pixels. */
export function decodePng(bytes: Uint8Array): RgbaImage | null {
  if (bytes.length < 33) return null;
  for (let i = 0; i < 8; i++) if (bytes[i] !== PNG_SIG[i]) return null;
  let width = 0;
  let height = 0;
  let bitDepth = 0;
  let colorType = 0;
  const idats: Uint8Array[] = [];
  let off = 8;
  while (off + 12 <= bytes.length) {
    const len = readU32BE(bytes, off);
    const type = String.fromCharCode(bytes[off + 4]!, bytes[off + 5]!, bytes[off + 6]!, bytes[off + 7]!);
    if (off + 12 + len > bytes.length) break;
    const chunk = bytes.subarray(off + 8, off + 8 + len);
    if (type === 'IHDR' && len >= 13) {
      width = readU32BE(chunk, 0);
      height = readU32BE(chunk, 4);
      bitDepth = chunk[8]!;
      colorType = chunk[9]!;
    } else if (type === 'IDAT') {
      idats.push(chunk);
    } else if (type === 'IEND') {
      break;
    }
    off += 12 + len;
  }
  if (width === 0 || height === 0 || bitDepth !== 8) return null;
  const bpp = colorType === 6 ? 4 : colorType === 2 ? 3 : colorType === 0 ? 1 : colorType === 4 ? 2 : 0;
  if (bpp === 0) return null;
  const inflated = new Uint8Array(inflateSync(concatBytes(idats)));
  const stride = width * bpp;
  if (inflated.length < height * (stride + 1)) return null;
  const recon = new Uint8Array(height * stride);
  for (let y = 0; y < height; y++) {
    const filter = inflated[y * (stride + 1)]!;
    const srcOff = y * (stride + 1) + 1;
    const dstOff = y * stride;
    for (let x = 0; x < stride; x++) {
      const raw = inflated[srcOff + x]!;
      const a = x >= bpp ? recon[dstOff + x - bpp]! : 0;
      const b = y > 0 ? recon[dstOff - stride + x]! : 0;
      const c = x >= bpp && y > 0 ? recon[dstOff - stride + x - bpp]! : 0;
      let val = raw;
      if (filter === 1) val = (raw + a) & 0xff;
      else if (filter === 2) val = (raw + b) & 0xff;
      else if (filter === 3) val = (raw + ((a + b) >> 1)) & 0xff;
      else if (filter === 4) val = (raw + paeth(a, b, c)) & 0xff;
      recon[dstOff + x] = val;
    }
  }
  const rgba = new Uint8Array(width * height * 4);
  for (let i = 0; i < width * height; i++) {
    if (colorType === 6) {
      rgba[i * 4] = recon[i * 4]!;
      rgba[i * 4 + 1] = recon[i * 4 + 1]!;
      rgba[i * 4 + 2] = recon[i * 4 + 2]!;
      rgba[i * 4 + 3] = recon[i * 4 + 3]!;
    } else if (colorType === 2) {
      rgba[i * 4] = recon[i * 3]!;
      rgba[i * 4 + 1] = recon[i * 3 + 1]!;
      rgba[i * 4 + 2] = recon[i * 3 + 2]!;
      rgba[i * 4 + 3] = 255;
    } else if (colorType === 0) {
      const g = recon[i]!;
      rgba[i * 4] = g;
      rgba[i * 4 + 1] = g;
      rgba[i * 4 + 2] = g;
      rgba[i * 4 + 3] = 255;
    } else if (colorType === 4) {
      const g = recon[i * 2]!;
      rgba[i * 4] = g;
      rgba[i * 4 + 1] = g;
      rgba[i * 4 + 2] = g;
      rgba[i * 4 + 3] = recon[i * 2 + 1]!;
    }
  }
  return { width, height, data: rgba };
}

/** Strips ancillary metadata chunks (eXIf, tEXt, zTXt, iTXt) from a PNG. */
function stripPngMetadataChunks(bytes: Uint8Array): Uint8Array | null {
  const chunks: Uint8Array[] = [bytes.subarray(0, 8)];
  let off = 8;
  while (off + 12 <= bytes.length) {
    const len = readU32BE(bytes, off);
    if (off + 12 + len > bytes.length) break;
    const type = String.fromCharCode(bytes[off + 4]!, bytes[off + 5]!, bytes[off + 6]!, bytes[off + 7]!);
    if (type !== 'eXIf' && type !== 'tEXt' && type !== 'zTXt' && type !== 'iTXt') {
      chunks.push(bytes.subarray(off, off + 12 + len));
    }
    off += 12 + len;
    if (type === 'IEND') return concatBytes(chunks);
  }
  return null;
}

// ---- Minimal baseline JPEG decoder & encoder (for EXIF orientation baking + thumbnails) ----

const ZIGZAG = [
  0, 1, 8, 16, 9, 2, 3, 10, 17, 24, 32, 25, 18, 11, 4, 5, 12, 19, 26, 33, 40, 48, 41, 34, 27, 20, 13, 6, 7, 14, 21, 28,
  35, 42, 49, 56, 57, 50, 43, 36, 29, 22, 15, 23, 30, 37, 44, 51, 58, 59, 52, 45, 38, 31, 39, 46, 53, 60, 61, 54, 47, 55, 62, 63,
];

const STD_LUMA_QUANT = [
  16, 11, 10, 16, 24, 40, 51, 61, 12, 12, 14, 19, 26, 58, 60, 55, 14, 13, 16, 24, 40, 57, 69, 56, 14, 17, 22, 29, 51, 87, 80, 62,
  18, 22, 37, 56, 68, 109, 103, 77, 24, 35, 55, 64, 81, 104, 113, 92, 49, 64, 78, 87, 103, 121, 120, 101, 72, 92, 95, 98, 112, 100, 103, 99,
];

const STD_CHROMA_QUANT = [
  17, 18, 24, 47, 99, 99, 99, 99, 18, 21, 26, 66, 99, 99, 99, 99, 24, 26, 56, 99, 99, 99, 99, 99, 47, 66, 99, 99, 99, 99, 99, 99,
  99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99, 99,
];

const STD_DC_LUMA_NRCODES = [0, 1, 5, 1, 1, 1, 1, 1, 1, 0, 0, 0, 0, 0, 0, 0];
const STD_DC_LUMA_VALUES = [0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11];
const STD_AC_LUMA_NRCODES = [0, 2, 1, 3, 3, 2, 4, 3, 5, 5, 4, 4, 0, 0, 1, 0x7d];
const STD_AC_LUMA_VALUES = [
  0x01, 0x02, 0x03, 0x00, 0x04, 0x11, 0x05, 0x12, 0x21, 0x31, 0x41, 0x06, 0x13, 0x51, 0x61, 0x07,
  0x22, 0x71, 0x14, 0x32, 0x81, 0x91, 0xa1, 0x08, 0x23, 0x42, 0xb1, 0xc1, 0x15, 0x52, 0xd1, 0xf0,
  0x24, 0x33, 0x62, 0x72, 0x82, 0x09, 0x0a, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x25, 0x26, 0x27, 0x28,
  0x29, 0x2a, 0x34, 0x35, 0x36, 0x37, 0x38, 0x39, 0x3a, 0x43, 0x44, 0x45, 0x46, 0x47, 0x48, 0x49,
  0x4a, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a, 0x63, 0x64, 0x65, 0x66, 0x67, 0x68, 0x69,
  0x6a, 0x73, 0x74, 0x75, 0x76, 0x77, 0x78, 0x79, 0x7a, 0x83, 0x84, 0x85, 0x86, 0x87, 0x88, 0x89,
  0x8a, 0x92, 0x93, 0x94, 0x95, 0x96, 0x97, 0x98, 0x99, 0x9a, 0xa2, 0xa3, 0xa4, 0xa5, 0xa6, 0xa7,
  0xa8, 0xa9, 0xaa, 0xb2, 0xb3, 0xb4, 0xb5, 0xb6, 0xb7, 0xb8, 0xb9, 0xba, 0xc2, 0xc3, 0xc4, 0xc5,
  0xc6, 0xc7, 0xc8, 0xc9, 0xca, 0xd2, 0xd3, 0xd4, 0xd5, 0xd6, 0xd7, 0xd8, 0xd9, 0xda, 0xe1, 0xe2,
  0xe3, 0xe4, 0xe5, 0xe6, 0xe7, 0xe8, 0xe9, 0xea, 0xf1, 0xf2, 0xf3, 0xf4, 0xf5, 0xf6, 0xf7, 0xf8,
  0xf9, 0xfa,
];

function buildHuffEncodeTable(nrcodes: readonly number[], values: readonly number[]): Map<number, [number, number]> {
  const map = new Map<number, [number, number]>();
  let code = 0;
  let k = 0;
  for (let len = 1; len <= 16; len++) {
    for (let i = 0; i < nrcodes[len - 1]!; i++) {
      map.set(values[k++]!, [code, len]);
      code++;
    }
    code <<= 1;
  }
  return map;
}

const DC_ENC = buildHuffEncodeTable(STD_DC_LUMA_NRCODES, STD_DC_LUMA_VALUES);
const AC_ENC = buildHuffEncodeTable(STD_AC_LUMA_NRCODES, STD_AC_LUMA_VALUES);

const COS_TABLE = (() => {
  const t = new Float64Array(64);
  for (let u = 0; u < 8; u++) {
    for (let x = 0; x < 8; x++) {
      t[u * 8 + x] = Math.cos(((2 * x + 1) * u * Math.PI) / 16);
    }
  }
  return t;
})();

function fdct8x8(block: Float64Array, out: Float64Array): void {
  const tmp = new Float64Array(64);
  for (let y = 0; y < 8; y++) {
    for (let u = 0; u < 8; u++) {
      let sum = 0;
      for (let x = 0; x < 8; x++) sum += block[y * 8 + x]! * COS_TABLE[u * 8 + x]!;
      const cu = u === 0 ? 1 / Math.SQRT2 : 1;
      tmp[y * 8 + u] = 0.5 * cu * sum;
    }
  }
  for (let u = 0; u < 8; u++) {
    for (let v = 0; v < 8; v++) {
      let sum = 0;
      for (let y = 0; y < 8; y++) sum += tmp[y * 8 + u]! * COS_TABLE[v * 8 + y]!;
      const cv = v === 0 ? 1 / Math.SQRT2 : 1;
      out[v * 8 + u] = 0.5 * cv * sum;
    }
  }
}

function idct8x8(coeffs: Float64Array, out: Float64Array): void {
  const tmp = new Float64Array(64);
  for (let v = 0; v < 8; v++) {
    for (let x = 0; x < 8; x++) {
      let sum = 0;
      for (let u = 0; u < 8; u++) {
        const cu = u === 0 ? 1 / Math.SQRT2 : 1;
        sum += cu * coeffs[v * 8 + u]! * COS_TABLE[u * 8 + x]!;
      }
      tmp[v * 8 + x] = 0.5 * sum;
    }
  }
  for (let x = 0; x < 8; x++) {
    for (let y = 0; y < 8; y++) {
      let sum = 0;
      for (let v = 0; v < 8; v++) {
        const cv = v === 0 ? 1 / Math.SQRT2 : 1;
        sum += cv * tmp[v * 8 + x]! * COS_TABLE[v * 8 + y]!;
      }
      out[y * 8 + x] = 0.5 * sum;
    }
  }
}

function bitCategory(v: number): [number, number] {
  if (v === 0) return [0, 0];
  const abs = Math.abs(v);
  let bits = 0;
  let tmp = abs;
  while (tmp > 0) {
    bits++;
    tmp >>= 1;
  }
  const code = v > 0 ? v : v + (1 << bits) - 1;
  return [bits, code];
}

/** Encodes an RGBA image into a clean baseline 4:4:4 JFIF JPEG with zero EXIF/GPS metadata. */
export function encodeBaselineJpeg(img: RgbaImage): Uint8Array {
  const out: number[] = [];
  const pushU16 = (v: number) => out.push((v >> 8) & 0xff, v & 0xff);
  // SOI
  out.push(0xff, 0xd8);
  // APP0 JFIF
  out.push(0xff, 0xe0, 0x00, 0x10, 0x4a, 0x46, 0x49, 0x46, 0x00, 0x01, 0x01, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00);
  // DQT 0 (luma) & 1 (chroma)
  for (const [id, q] of [[0, STD_LUMA_QUANT], [1, STD_CHROMA_QUANT]] as const) {
    out.push(0xff, 0xdb);
    pushU16(67);
    out.push(id);
    for (let i = 0; i < 64; i++) out.push(q[ZIGZAG[i]!]!);
  }
  // SOF0 (8-bit, 3 components 4:4:4)
  out.push(0xff, 0xc0);
  pushU16(17);
  out.push(8);
  pushU16(img.height);
  pushU16(img.width);
  out.push(3, 1, 0x11, 0, 2, 0x11, 1, 3, 0x11, 1);
  // DHT DC 0 and AC 0 (used by all 3 components)
  out.push(0xff, 0xc4);
  pushU16(19 + STD_DC_LUMA_VALUES.length);
  out.push(0x00, ...STD_DC_LUMA_NRCODES, ...STD_DC_LUMA_VALUES);
  out.push(0xff, 0xc4);
  pushU16(19 + STD_AC_LUMA_VALUES.length);
  out.push(0x10, ...STD_AC_LUMA_NRCODES, ...STD_AC_LUMA_VALUES);
  // SOS
  out.push(0xff, 0xda);
  pushU16(12);
  out.push(3, 1, 0x00, 2, 0x00, 3, 0x00, 0, 63, 0);

  let bitBuf = 0;
  let bitCount = 0;
  const writeBits = (val: number, len: number) => {
    bitBuf = (bitBuf << len) | (val & ((1 << len) - 1));
    bitCount += len;
    while (bitCount >= 8) {
      bitCount -= 8;
      const b = (bitBuf >> bitCount) & 0xff;
      out.push(b);
      if (b === 0xff) out.push(0x00);
    }
  };

  const prevDC = [0, 0, 0];
  const block = new Float64Array(64);
  const dct = new Float64Array(64);
  const quant = new Int32Array(64);
  const quants = [STD_LUMA_QUANT, STD_CHROMA_QUANT, STD_CHROMA_QUANT];

  for (let by = 0; by < img.height; by += 8) {
    for (let bx = 0; bx < img.width; bx += 8) {
      for (let c = 0; c < 3; c++) {
        for (let y = 0; y < 8; y++) {
          const sy = Math.min(by + y, img.height - 1);
          for (let x = 0; x < 8; x++) {
            const sx = Math.min(bx + x, img.width - 1);
            const idx = (sy * img.width + sx) * 4;
            const r = img.data[idx]!;
            const g = img.data[idx + 1]!;
            const b = img.data[idx + 2]!;
            let v: number;
            if (c === 0) v = 0.299 * r + 0.587 * g + 0.114 * b - 128;
            else if (c === 1) v = -0.168736 * r - 0.331264 * g + 0.5 * b;
            else v = 0.5 * r - 0.418688 * g - 0.081312 * b;
            block[y * 8 + x] = v;
          }
        }
        fdct8x8(block, dct);
        const q = quants[c]!;
        for (let i = 0; i < 64; i++) {
          const z = ZIGZAG[i]!;
          quant[i] = Math.round(dct[z]! / q[z]!);
        }
        const diff = quant[0]! - prevDC[c]!;
        prevDC[c] = quant[0]!;
        const [dcCat, dcBits] = bitCategory(diff);
        const [dcCode, dcLen] = DC_ENC.get(dcCat)!;
        writeBits(dcCode, dcLen);
        if (dcCat > 0) writeBits(dcBits, dcCat);

        let zeroRun = 0;
        for (let i = 1; i < 64; i++) {
          const v = quant[i]!;
          if (v === 0) {
            zeroRun++;
            continue;
          }
          while (zeroRun >= 16) {
            const [zCode, zLen] = AC_ENC.get(0xf0)!;
            writeBits(zCode, zLen);
            zeroRun -= 16;
          }
          const [cat, bits] = bitCategory(v);
          const sym = (zeroRun << 4) | cat;
          const [acCode, acLen] = AC_ENC.get(sym)!;
          writeBits(acCode, acLen);
          writeBits(bits, cat);
          zeroRun = 0;
        }
        if (zeroRun > 0) {
          const [eobCode, eobLen] = AC_ENC.get(0x00)!;
          writeBits(eobCode, eobLen);
        }
      }
    }
  }
  if (bitCount > 0) writeBits((1 << (8 - bitCount)) - 1, 8 - bitCount);
  out.push(0xff, 0xd9);
  return new Uint8Array(out);
}

interface HuffDecodeTable {
  readonly byLen: Map<number, number>[];
}

function buildHuffDecodeTable(counts: Uint8Array, vals: Uint8Array): HuffDecodeTable {
  const byLen: Map<number, number>[] = Array.from({ length: 17 }, () => new Map());
  let code = 0;
  let k = 0;
  for (let len = 1; len <= 16; len++) {
    for (let i = 0; i < counts[len - 1]!; i++) {
      byLen[len]!.set(code, vals[k++]!);
      code++;
    }
    code <<= 1;
  }
  return { byLen };
}

/** Decodes baseline (SOF0) JPEG into RGBA pixels. Returns null on progressive/unsupported JPEGs. */
export function decodeBaselineJpeg(bytes: Uint8Array): RgbaImage | null {
  if (bytes.length < 4 || bytes[0] !== 0xff || bytes[1] !== 0xd8) return null;
  const quants = new Map<number, number[]>();
  const dcTables = new Map<number, HuffDecodeTable>();
  const acTables = new Map<number, HuffDecodeTable>();
  let width = 0;
  let height = 0;
  interface Comp {
    id: number;
    h: number;
    v: number;
    q: number;
    dc: number;
    ac: number;
  }
  const comps: Comp[] = [];
  let sosOffset = -1;

  let i = 2;
  while (i + 1 < bytes.length) {
    if (bytes[i] !== 0xff) {
      i++;
      continue;
    }
    while (i < bytes.length && bytes[i] === 0xff) i++;
    if (i >= bytes.length) break;
    const marker = bytes[i++]!;
    if (marker === 0xd9) break;
    if (marker === 0x01 || (marker >= 0xd0 && marker <= 0xd8)) continue;
    if (i + 2 > bytes.length) break;
    const segLen = readU16BE(bytes, i);
    if (segLen < 2 || i + segLen > bytes.length) break;
    const seg = bytes.subarray(i + 2, i + segLen);
    if (marker === 0xdb) {
      let o = 0;
      while (o < seg.length) {
        const pqTq = seg[o++]!;
        const pq = pqTq >> 4;
        const tq = pqTq & 0x0f;
        const table = new Array<number>(64);
        for (let k = 0; k < 64; k++) {
          table[ZIGZAG[k]!] = pq === 0 ? seg[o++]! : ((seg[o++]! << 8) | seg[o++]!);
        }
        quants.set(tq, table);
      }
    } else if (marker === 0xc4) {
      let o = 0;
      while (o + 17 <= seg.length) {
        const tcTh = seg[o++]!;
        const tc = tcTh >> 4;
        const th = tcTh & 0x0f;
        const counts = seg.subarray(o, o + 16);
        o += 16;
        let total = 0;
        for (let k = 0; k < 16; k++) total += counts[k]!;
        if (o + total > seg.length) return null;
        const vals = seg.subarray(o, o + total);
        o += total;
        const table = buildHuffDecodeTable(counts, vals);
        if (tc === 0) dcTables.set(th, table);
        else acTables.set(th, table);
      }
    } else if (marker === 0xc0) {
      if (seg.length < 6 || seg[0] !== 8) return null;
      height = readU16BE(seg, 1);
      width = readU16BE(seg, 3);
      const n = seg[5]!;
      comps.length = 0;
      for (let c = 0; c < n; c++) {
        const id = seg[6 + c * 3]!;
        const hv = seg[6 + c * 3 + 1]!;
        const q = seg[6 + c * 3 + 2]!;
        comps.push({ id, h: hv >> 4, v: hv & 0x0f, q, dc: 0, ac: 0 });
      }
    } else if (marker === 0xc2) {
      return null; // progressive not supported in zero-dep decoder
    } else if (marker === 0xda) {
      const ns = seg[0]!;
      for (let s = 0; s < ns; s++) {
        const cid = seg[1 + s * 2]!;
        const tdTa = seg[1 + s * 2 + 1]!;
        const comp = comps.find(c => c.id === cid);
        if (comp) {
          comp.dc = tdTa >> 4;
          comp.ac = tdTa & 0x0f;
        }
      }
      sosOffset = i + segLen;
      break;
    }
    i += segLen;
  }
  if (sosOffset < 0 || width === 0 || height === 0 || comps.length === 0) return null;

  let pos = sosOffset;
  let bitBuf = 0;
  let bitCount = 0;
  const readBit = (): number => {
    if (bitCount === 0) {
      if (pos >= bytes.length) return 0;
      const b = bytes[pos++]!;
      if (b === 0xff && pos < bytes.length && bytes[pos] === 0x00) pos++;
      bitBuf = b;
      bitCount = 8;
    }
    bitCount--;
    return (bitBuf >> bitCount) & 1;
  };
  const readBits = (n: number): number => {
    let v = 0;
    for (let k = 0; k < n; k++) v = (v << 1) | readBit();
    return v;
  };
  const decodeHuff = (t: HuffDecodeTable): number => {
    let code = 0;
    for (let len = 1; len <= 16; len++) {
      code = (code << 1) | readBit();
      const sym = t.byLen[len]!.get(code);
      if (sym !== undefined) return sym;
    }
    return 0;
  };
  const extend = (v: number, n: number): number => (n === 0 ? 0 : v < 1 << (n - 1) ? v - ((1 << n) - 1) : v);

  const maxH = Math.max(...comps.map(c => c.h));
  const maxV = Math.max(...comps.map(c => c.v));
  const mcuW = maxH * 8;
  const mcuH = maxV * 8;
  const mcuCols = Math.ceil(width / mcuW);
  const mcuRows = Math.ceil(height / mcuH);
  const planes = comps.map(c => new Float64Array(mcuCols * c.h * 8 * mcuRows * c.v * 8));
  const prevDC = comps.map(() => 0);
  const coeffs = new Float64Array(64);
  const spatial = new Float64Array(64);

  for (let mr = 0; mr < mcuRows; mr++) {
    for (let mc = 0; mc < mcuCols; mc++) {
      for (let ci = 0; ci < comps.length; ci++) {
        const comp = comps[ci]!;
        const q = quants.get(comp.q);
        const dcT = dcTables.get(comp.dc);
        const acT = acTables.get(comp.ac);
        if (!q || !dcT || !acT) return null;
        const planeW = mcuCols * comp.h * 8;
        const plane = planes[ci]!;
        for (let bv = 0; bv < comp.v; bv++) {
          for (let bh = 0; bh < comp.h; bh++) {
            coeffs.fill(0);
            const dcLen = decodeHuff(dcT);
            const dcDiff = extend(readBits(dcLen), dcLen);
            prevDC[ci] = prevDC[ci]! + dcDiff;
            coeffs[0] = prevDC[ci]! * q[0]!;
            let k = 1;
            while (k < 64) {
              const sym = decodeHuff(acT);
              if (sym === 0) break;
              const run = sym >> 4;
              const len = sym & 0x0f;
              k += run;
              if (k >= 64) break;
              const val = extend(readBits(len), len);
              const z = ZIGZAG[k]!;
              coeffs[z] = val * q[z]!;
              k++;
            }
            idct8x8(coeffs, spatial);
            const bx = (mc * comp.h + bh) * 8;
            const by = (mr * comp.v + bv) * 8;
            for (let y = 0; y < 8; y++) {
              for (let x = 0; x < 8; x++) {
                plane[(by + y) * planeW + (bx + x)] = spatial[y * 8 + x]! + 128;
              }
            }
          }
        }
      }
    }
  }

  const rgba = new Uint8Array(width * height * 4);
  const clamp = (v: number) => (v < 0 ? 0 : v > 255 ? 255 : Math.round(v));
  for (let y = 0; y < height; y++) {
    for (let x = 0; x < width; x++) {
      const idx = (y * width + x) * 4;
      const sample = (ci: number): number => {
        const comp = comps[ci]!;
        const planeW = mcuCols * comp.h * 8;
        const px = Math.floor((x * comp.h) / maxH);
        const py = Math.floor((y * comp.v) / maxV);
        return planes[ci]![py * planeW + px]!;
      };
      if (comps.length === 1) {
        const g = clamp(sample(0));
        rgba[idx] = g;
        rgba[idx + 1] = g;
        rgba[idx + 2] = g;
        rgba[idx + 3] = 255;
      } else {
        const Y = sample(0);
        const Cb = sample(1) - 128;
        const Cr = sample(2) - 128;
        rgba[idx] = clamp(Y + 1.402 * Cr);
        rgba[idx + 1] = clamp(Y - 0.344136 * Cb - 0.714136 * Cr);
        rgba[idx + 2] = clamp(Y + 1.772 * Cb);
        rgba[idx + 3] = 255;
      }
    }
  }
  return { width, height, data: rgba };
}

// ---- EXIF orientation pixel transform (1..8) ----

/** Applies EXIF Orientation (1..8) to RGBA pixels so orientation is baked in. */
export function applyExifOrientation(img: RgbaImage, orientation: number): RgbaImage {
  if (orientation <= 1 || orientation > 8) return img;
  const swap = orientation >= 5;
  const dstW = swap ? img.height : img.width;
  const dstH = swap ? img.width : img.height;
  const out = new Uint8Array(dstW * dstH * 4);
  for (let y = 0; y < img.height; y++) {
    for (let x = 0; x < img.width; x++) {
      let dx = x;
      let dy = y;
      switch (orientation) {
        case 2: dx = img.width - 1 - x; dy = y; break;
        case 3: dx = img.width - 1 - x; dy = img.height - 1 - y; break;
        case 4: dx = x; dy = img.height - 1 - y; break;
        case 5: dx = y; dy = x; break;
        case 6: dx = img.height - 1 - y; dy = x; break;
        case 7: dx = img.height - 1 - y; dy = img.width - 1 - x; break;
        case 8: dx = y; dy = img.width - 1 - x; break;
      }
      const src = (y * img.width + x) * 4;
      const dst = (dy * dstW + dx) * 4;
      out[dst] = img.data[src]!;
      out[dst + 1] = img.data[src + 1]!;
      out[dst + 2] = img.data[src + 2]!;
      out[dst + 3] = img.data[src + 3]!;
    }
  }
  return { width: dstW, height: dstH, data: out };
}

// ---- Resize (area-averaging box filter) ----

function resizeImage(img: RgbaImage, maxWidth: number, maxHeight: number): RgbaImage {
  if (img.width <= maxWidth && img.height <= maxHeight) return img;
  const scale = Math.min(maxWidth / img.width, maxHeight / img.height);
  const dstW = Math.max(1, Math.round(img.width * scale));
  const dstH = Math.max(1, Math.round(img.height * scale));
  const out = new Uint8Array(dstW * dstH * 4);
  for (let dy = 0; dy < dstH; dy++) {
    const sy0 = Math.floor((dy * img.height) / dstH);
    const sy1 = Math.max(sy0 + 1, Math.floor(((dy + 1) * img.height) / dstH));
    for (let dx = 0; dx < dstW; dx++) {
      const sx0 = Math.floor((dx * img.width) / dstW);
      const sx1 = Math.max(sx0 + 1, Math.floor(((dx + 1) * img.width) / dstW));
      let r = 0, g = 0, b = 0, a = 0, count = 0;
      for (let sy = sy0; sy < sy1 && sy < img.height; sy++) {
        for (let sx = sx0; sx < sx1 && sx < img.width; sx++) {
          const i = (sy * img.width + sx) * 4;
          r += img.data[i]!;
          g += img.data[i + 1]!;
          b += img.data[i + 2]!;
          a += img.data[i + 3]!;
          count++;
        }
      }
      const o = (dy * dstW + dx) * 4;
      out[o] = Math.round(r / count);
      out[o + 1] = Math.round(g / count);
      out[o + 2] = Math.round(b / count);
      out[o + 3] = Math.round(a / count);
    }
  }
  return { width: dstW, height: dstH, data: out };
}

// ---- Standard BlurHash encoder (Base83, 4x3 components) ----

const BASE83 = '0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz#$%*+,-.:;=?@[]^_{|}~';

function encodeBase83(value: number, length: number): string {
  let out = '';
  for (let i = 1; i <= length; i++) {
    const digit = Math.floor(value / 83 ** (length - i)) % 83;
    out += BASE83[digit]!;
  }
  return out;
}

function srgbToLinear(v: number): number {
  const f = v / 255;
  return f <= 0.04045 ? f / 12.92 : ((f + 0.055) / 1.055) ** 2.4;
}

function linearToSrgb(v: number): number {
  const c = Math.max(0, Math.min(1, v));
  return c <= 0.0031308 ? Math.round(c * 12.92 * 255 + 0.5) : Math.round((1.055 * c ** (1 / 2.4) - 0.055) * 255 + 0.5);
}

function signPow(val: number, exp: number): number {
  return Math.sign(val) * Math.abs(val) ** exp;
}

/** Encodes an RGBA image into a compact standard BlurHash string (4x3 components). */
export function encodeBlurhash(img: RgbaImage, cx = 4, cy = 3): string {
  const small = resizeImage(img, 32, 32);
  const factors: [number, number, number][] = [];
  for (let j = 0; j < cy; j++) {
    for (let i = 0; i < cx; i++) {
      const norm = i === 0 && j === 0 ? 1 : 2;
      let r = 0, g = 0, b = 0;
      for (let y = 0; y < small.height; y++) {
        const cosY = Math.cos((Math.PI * j * y) / small.height);
        for (let x = 0; x < small.width; x++) {
          const basis = norm * Math.cos((Math.PI * i * x) / small.width) * cosY;
          const idx = (y * small.width + x) * 4;
          r += basis * srgbToLinear(small.data[idx]!);
          g += basis * srgbToLinear(small.data[idx + 1]!);
          b += basis * srgbToLinear(small.data[idx + 2]!);
        }
      }
      const scale = 1 / (small.width * small.height);
      factors.push([r * scale, g * scale, b * scale]);
    }
  }
  const dc = factors[0]!;
  const ac = factors.slice(1);
  let hash = encodeBase83(cx - 1 + (cy - 1) * 9, 1);
  let maxVal = 1;
  if (ac.length > 0) {
    let actualMax = 0;
    for (const [r, g, b] of ac) actualMax = Math.max(actualMax, Math.abs(r), Math.abs(g), Math.abs(b));
    const quantMax = Math.max(0, Math.min(82, Math.floor(actualMax * 166 - 0.5)));
    maxVal = (quantMax + 1) / 166;
    hash += encodeBase83(quantMax, 1);
  } else {
    hash += encodeBase83(0, 1);
  }
  const dcVal = (linearToSrgb(dc[0]) << 16) + (linearToSrgb(dc[1]) << 8) + linearToSrgb(dc[2]);
  hash += encodeBase83(dcVal, 4);
  for (const [r, g, b] of ac) {
    const qr = Math.max(0, Math.min(18, Math.floor(signPow(r / maxVal, 0.5) * 9 + 9.5)));
    const qg = Math.max(0, Math.min(18, Math.floor(signPow(g / maxVal, 0.5) * 9 + 9.5)));
    const qb = Math.max(0, Math.min(18, Math.floor(signPow(b / maxVal, 0.5) * 9 + 9.5)));
    hash += encodeBase83(qr * 19 * 19 + qg * 19 + qb, 2);
  }
  return hash;
}

function sha256Hex(bytes: Uint8Array): string {
  return Array.from(new Sha256().update(bytes).digest(), b => b.toString(16).padStart(2, '0')).join('');
}

function decodeSupported(mediaType: string, bytes: Uint8Array): RgbaImage | null {
  if (mediaType === 'image/png') return decodePng(bytes);
  if (mediaType === 'image/jpeg') return decodeBaselineJpeg(bytes);
  return null;
}

/** Reference image FileProcessor (#933, D159). */
export const imageMediaProcessor = defineProvider({
  name: 'image-media',
  implements: 'files',
  config: {
    MAX_IMAGE_PIXELS: { optional: true, description: 'Maximum pixel count (width * height) allowed before decode; 25000000 when unset.' },
  },
  create(settings): FileProcessor {
    const defaultMaxPixels = Number(settings.optionalText('MAX_IMAGE_PIXELS') ?? DEFAULT_MAX_IMAGE_PIXELS);
    return {
      mediaTypes: [...SUPPORTED],

      async extractText() {
        return null;
      },

      async preview(file: FileInput, options: PreviewOptions = {}): Promise<Preview | null> {
        if (!readsMediaType(SUPPORTED, file.mediaType)) return null;
        const sniffed = sniffMediaType(file.bytes);
        const dims = readImageDimensions(file.bytes);
        if (dims && BigInt(dims.width) * BigInt(dims.height) > BigInt(defaultMaxPixels)) {
          throw new Error(`image-media: dimensions ${dims.width}x${dims.height} exceed maxImagePixels ${defaultMaxPixels}`);
        }
        const decoded = decodeSupported(sniffed, file.bytes);
        if (!decoded) return null;
        const maxWidth = options.maxWidth ?? 320;
        const maxHeight = options.maxHeight ?? 320;
        const thumb = resizeImage(decoded, maxWidth, maxHeight);
        if (options.format === 'jpeg') {
          return { mediaType: 'image/jpeg', bytes: encodeBaselineJpeg(thumb), width: thumb.width, height: thumb.height };
        }
        return { mediaType: 'image/png', bytes: encodePng(thumb), width: thumb.width, height: thumb.height };
      },

      async sanitize(file: FileInput, options: SanitizeOptions = {}): Promise<SanitizeResult | null> {
        if (!readsMediaType(SUPPORTED, file.mediaType)) return null;
        const sniffed = sniffMediaType(file.bytes);
        const dims = readImageDimensions(file.bytes);
        const maxPixels = options.maxImagePixels ?? defaultMaxPixels;
        if (dims && BigInt(dims.width) * BigInt(dims.height) > BigInt(maxPixels)) {
          throw new Error(`image-media: dimensions ${dims.width}x${dims.height} exceed maxImagePixels ${maxPixels}`);
        }
        if (sniffed === 'image/jpeg') {
          const orientation = readJpegExifOrientation(file.bytes);
          if (orientation !== 1) {
            const decoded = decodeBaselineJpeg(file.bytes);
            // Removing the orientation tag without rotating the pixels
            // would change the displayed image.
            if (!decoded) return null;
            const oriented = applyExifOrientation(decoded, orientation);
            const outBytes = encodeBaselineJpeg(oriented);
            return {
              bytes: outBytes,
              mediaType: 'image/jpeg',
              sha256: sha256Hex(outBytes),
              metadata: {
                sniffedMediaType: 'image/jpeg',
                width: oriented.width,
                height: oriented.height,
                blurhash: encodeBlurhash(oriented),
              },
              strippedMetadata: true,
            };
          }
          const stripped = cleanJpeg(file.bytes);
          if (!stripped) return null;
          const decoded = decodeBaselineJpeg(stripped.bytes);
          return {
            bytes: stripped.bytes,
            mediaType: 'image/jpeg',
            sha256: sha256Hex(stripped.bytes),
            metadata: {
              sniffedMediaType: 'image/jpeg',
              ...(dims ? { width: dims.width, height: dims.height } : {}),
              ...(decoded ? { blurhash: encodeBlurhash(decoded) } : {}),
            },
            strippedMetadata: true,
          };
        }
        if (sniffed === 'image/png') {
          const stripped = stripPngMetadataChunks(file.bytes);
          if (!stripped) return null;
          const decoded = decodePng(stripped);
          return {
            bytes: stripped,
            mediaType: 'image/png',
            sha256: sha256Hex(stripped),
            metadata: {
              sniffedMediaType: 'image/png',
              ...(dims ? { width: dims.width, height: dims.height } : {}),
              ...(decoded ? { blurhash: encodeBlurhash(decoded) } : {}),
            },
            strippedMetadata: true,
          };
        }
        // The next processor may be able to rewrite GIF or WebP.
        return null;
      },

      async inspect(file: FileInput, options: InspectOptions = {}): Promise<MediaMetadata | null> {
        if (!readsMediaType(SUPPORTED, file.mediaType)) return null;
        const sniffed = sniffMediaType(file.bytes);
        const dims = readImageDimensions(file.bytes);
        if (dims && BigInt(dims.width) * BigInt(dims.height) > BigInt(defaultMaxPixels)) {
          throw new Error(`image-media: dimensions ${dims.width}x${dims.height} exceed maxImagePixels ${defaultMaxPixels}`);
        }
        let blurhash: string | undefined;
        if (options.blurhash) {
          const decoded = decodeSupported(sniffed, file.bytes);
          if (decoded) blurhash = encodeBlurhash(decoded);
        }
        return {
          sniffedMediaType: sniffed,
          ...(dims ? { width: dims.width, height: dims.height } : {}),
          ...(blurhash ? { blurhash } : {}),
        };
      },
    };
  },
});

export default imageMediaProcessor;
