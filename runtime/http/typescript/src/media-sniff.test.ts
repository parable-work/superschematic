import { describe, expect, test } from 'bun:test';
import {
  DEFAULT_MAX_IMAGE_PIXELS,
  hasSvgActiveContent,
  isBlockedMediaType,
  isSniffedMediaTypeCompatible,
  readImageDimensions,
  sniffMediaType,
} from './media-sniff';

const enc = (s: string): Uint8Array => new TextEncoder().encode(s);

function pngHeader(width: number, height: number): Uint8Array {
  const b = new Uint8Array(24);
  b.set([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 13, 0x49, 0x48, 0x44, 0x52], 0);
  const dv = new DataView(b.buffer);
  dv.setUint32(16, width, false);
  dv.setUint32(20, height, false);
  return b;
}

function jpegSofHeader(width: number, height: number): Uint8Array {
  // SOI + APP0 (empty) + SOF0 (length 11, precision 8, height, width, 1 component)
  return new Uint8Array([
    0xff, 0xd8,
    0xff, 0xe0, 0x00, 0x02,
    0xff, 0xc0, 0x00, 0x0b, 0x08,
    (height >> 8) & 0xff, height & 0xff,
    (width >> 8) & 0xff, width & 0xff,
    0x01, 0x01, 0x11, 0x00,
    0xff, 0xd9,
  ]);
}

function gifHeader(width: number, height: number): Uint8Array {
  const b = new Uint8Array(10);
  b.set(enc('GIF89a'), 0);
  b[6] = width & 0xff;
  b[7] = (width >> 8) & 0xff;
  b[8] = height & 0xff;
  b[9] = (height >> 8) & 0xff;
  return b;
}

function webpVp8xHeader(width: number, height: number): Uint8Array {
  const b = new Uint8Array(30);
  b.set(enc('RIFF'), 0);
  b.set(enc('WEBP'), 8);
  b.set(enc('VP8X'), 12);
  const w = width - 1;
  const h = height - 1;
  b[24] = w & 0xff;
  b[25] = (w >> 8) & 0xff;
  b[26] = (w >> 16) & 0xff;
  b[27] = h & 0xff;
  b[28] = (h >> 8) & 0xff;
  b[29] = (h >> 16) & 0xff;
  return b;
}

function webpVp8Header(width: number, height: number): Uint8Array {
  const b = new Uint8Array(30);
  b.set(enc('RIFF'), 0);
  b.set(enc('WEBP'), 8);
  b.set(enc('VP8 '), 12);
  b[23] = 0x9d;
  b[24] = 0x01;
  b[25] = 0x2a;
  b[26] = width & 0xff;
  b[27] = (width >> 8) & 0x3f;
  b[28] = height & 0xff;
  b[29] = (height >> 8) & 0x3f;
  return b;
}

function webpVp8lHeader(width: number, height: number): Uint8Array {
  const b = new Uint8Array(30);
  b.set(enc('RIFF'), 0);
  b.set(enc('WEBP'), 8);
  b.set(enc('VP8L'), 12);
  b[20] = 0x2f;
  const bits = ((width - 1) & 0x3fff) | (((height - 1) & 0x3fff) << 14);
  b[21] = bits & 0xff;
  b[22] = (bits >> 8) & 0xff;
  b[23] = (bits >> 16) & 0xff;
  b[24] = (bits >> 24) & 0xff;
  return b;
}

function ftypHeader(major: string, compat = ''): Uint8Array {
  const size = 16 + compat.length;
  const b = new Uint8Array(size);
  new DataView(b.buffer).setUint32(0, size, false);
  b.set(enc('ftyp'), 4);
  b.set(enc(major), 8);
  if (compat) b.set(enc(compat), 16);
  return b;
}

describe('media-sniff magic-byte detection (#933)', () => {
  test('sniffs valid images, video, audio, documents, archives, and UTF-8 text', () => {
    expect(sniffMediaType(jpegSofHeader(320, 240))).toBe('image/jpeg');
    expect(sniffMediaType(pngHeader(640, 480))).toBe('image/png');
    expect(sniffMediaType(gifHeader(100, 50))).toBe('image/gif');
    expect(sniffMediaType(webpVp8xHeader(800, 600))).toBe('image/webp');
    expect(sniffMediaType(ftypHeader('avif', 'mif1'))).toBe('image/avif');
    expect(sniffMediaType(ftypHeader('isom', 'mp41'))).toBe('video/mp4');
    expect(sniffMediaType(ftypHeader('qt  '))).toBe('video/quicktime');
    expect(sniffMediaType(new Uint8Array([0x49, 0x44, 0x33, 0x03, 0x00]))).toBe('audio/mpeg');
    expect(sniffMediaType(enc('OggS\x00\x02'))).toBe('audio/ogg');
    expect(sniffMediaType(enc('RIFF\x24\x00\x00\x00WAVEfmt '))).toBe('audio/wav');
    expect(sniffMediaType(enc('fLaC\x00\x00\x00\x22'))).toBe('audio/flac');
    expect(sniffMediaType(enc('%PDF-1.7\n'))).toBe('application/pdf');
    expect(sniffMediaType(new Uint8Array([0x50, 0x4b, 0x03, 0x04, 0x14, 0x00]))).toBe('application/zip');
    expect(sniffMediaType(enc('Hello, plain UTF-8 text!\n'))).toBe('text/plain');
    expect(sniffMediaType(enc('<svg xmlns="http://www.w3.org/2000/svg"><circle r="5"/></svg>'))).toBe('image/svg+xml');
  });

  test('detects and blocks executables, scripts, and HTML spoofed as images or PDF', () => {
    const elf = new Uint8Array([0x7f, 0x45, 0x4c, 0x46, 0x02, 0x01, 0x01, 0x00]);
    const pe = new Uint8Array([0x4d, 0x5a, 0x90, 0x00, 0x03, 0x00]);
    const macho = new Uint8Array([0xcf, 0xfa, 0xed, 0xfe, 0x0c, 0x00]);
    const html = enc('<!DOCTYPE html><html><script>alert(1)</script></html>');
    const shebang = enc('#!/bin/sh\nrm -rf /\n');

    expect(sniffMediaType(elf)).toBe('application/x-elf');
    expect(sniffMediaType(pe)).toBe('application/vnd.microsoft.portable-executable');
    expect(sniffMediaType(macho)).toBe('application/x-mach-binary');
    expect(sniffMediaType(html)).toBe('text/html');
    expect(sniffMediaType(shebang)).toBe('application/x-executable');

    for (const bad of [elf, pe, macho, html, shebang]) {
      const sniffed = sniffMediaType(bad);
      expect(isBlockedMediaType(sniffed)).toBe(true);
      expect(isSniffedMediaTypeCompatible('image/png', sniffed, ['image/*'])).toBe(false);
      expect(isSniffedMediaTypeCompatible('application/pdf', sniffed, ['application/pdf'])).toBe(false);
    }
  });

  test('detects active SVG scripts, event handlers, numeric entities, and foreignObject', () => {
    expect(hasSvgActiveContent(enc('<svg><circle cx="5" cy="5" r="4"/></svg>'))).toBe(false);
    expect(hasSvgActiveContent(enc('<svg><script>alert(1)</script></svg>'))).toBe(true);
    expect(hasSvgActiveContent(enc('<svg onload="alert(1)"></svg>'))).toBe(true);
    expect(hasSvgActiveContent(enc('<svg><a href="javascript:alert(1)">x</a></svg>'))).toBe(true);
    expect(hasSvgActiveContent(enc('<svg><a href="&#x6a;avascript:alert(1)">x</a></svg>'))).toBe(true);
    expect(hasSvgActiveContent(enc('<svg><foreignObject><body/></foreignObject></svg>'))).toBe(true);
  });

  test('accepts Office OpenXML ZIP compatibility and text aliases', () => {
    expect(
      isSniffedMediaTypeCompatible(
        'application/vnd.openxmlformats-officedocument.wordprocessingml.document',
        'application/zip',
        ['application/vnd.openxmlformats-officedocument.*'],
      ),
    ).toBe(true);
    expect(isSniffedMediaTypeCompatible('text/markdown', 'text/plain', ['text/*'])).toBe(true);
    expect(isSniffedMediaTypeCompatible('image/png', 'image/jpeg', ['image/*'])).toBe(false);
  });

  test('reads header-only image dimensions including decompression-bomb headers', () => {
    expect(readImageDimensions(pngHeader(640, 480))).toEqual({ width: 640, height: 480 });
    expect(readImageDimensions(jpegSofHeader(1920, 1080))).toEqual({ width: 1920, height: 1080 });
    expect(readImageDimensions(gifHeader(120, 90))).toEqual({ width: 120, height: 90 });
    expect(readImageDimensions(webpVp8Header(320, 200))).toEqual({ width: 320, height: 200 });
    expect(readImageDimensions(webpVp8lHeader(256, 128))).toEqual({ width: 256, height: 128 });
    expect(readImageDimensions(webpVp8xHeader(4096, 2160))).toEqual({ width: 4096, height: 2160 });

    // 50000 x 50000 PNG header (2.5 GP >> 25 MP cap) parsed without decoding pixels.
    const bomb = readImageDimensions(pngHeader(50_000, 50_000));
    expect(bomb).toEqual({ width: 50_000, height: 50_000 });
    expect(bomb!.width * bomb!.height).toBeGreaterThan(DEFAULT_MAX_IMAGE_PIXELS);
  });
});
