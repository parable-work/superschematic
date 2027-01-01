import { describe, it } from 'node:test';
import assert from 'node:assert/strict';
import {
  decodeBaselineJpeg,
  encodeBaselineJpeg,
  encodePng,
  imageMediaProcessor,
  readJpegExifOrientation,
  type RgbaImage,
} from '../providers/image-media/src/index.ts';
import { createLogger } from '@superschematic/http-runtime';
import { ProviderSettings, extensionPrincipal, type FileProcessor } from '@superschematic/http-runtime/providers';

function makeAsymmetricRgba(width: number, height: number): RgbaImage {
  const data = new Uint8Array(width * height * 4);
  for (let y = 0; y < height; y++) {
    for (let x = 0; x < width; x++) {
      const i = (y * width + x) * 4;
      if (y < height / 2 && x < width / 2) {
        data[i] = 250; data[i + 1] = 10; data[i + 2] = 10; data[i + 3] = 255; // red top-left
      } else {
        data[i] = 10; data[i + 1] = 20; data[i + 2] = 245; data[i + 3] = 255; // blue elsewhere
      }
    }
  }
  return { width, height, data };
}

function injectExifGpsAndOrientation(jpeg: Uint8Array, orientation: number): Uint8Array {
  const gpsText = new TextEncoder().encode('GPS_LAT=37.7749_LON=-122.4194');
  const tiffLen = 6 + 8 + 2 + 24 + 4 + gpsText.length;
  const app1 = new Uint8Array(4 + tiffLen);
  const view = new DataView(app1.buffer);
  app1[0] = 0xff;
  app1[1] = 0xe1;
  view.setUint16(2, 2 + tiffLen, false);
  app1.set(new TextEncoder().encode('Exif\0\0'), 4);
  const t0 = 10;
  app1[t0] = 0x49; app1[t0 + 1] = 0x49; // II little-endian
  view.setUint16(t0 + 2, 42, true);
  view.setUint32(t0 + 4, 8, true);
  view.setUint16(t0 + 8, 2, true); // 2 IFD0 entries
  // Orientation (0x0112)
  view.setUint16(t0 + 10, 0x0112, true);
  view.setUint16(t0 + 12, 3, true);
  view.setUint32(t0 + 14, 1, true);
  view.setUint16(t0 + 18, orientation, true);
  // GPSInfo (0x8825)
  view.setUint16(t0 + 22, 0x8825, true);
  view.setUint16(t0 + 24, 4, true);
  view.setUint32(t0 + 26, 1, true);
  view.setUint32(t0 + 30, 38, true);
  view.setUint32(t0 + 34, 0, true);
  app1.set(gpsText, t0 + 38);

  const out = new Uint8Array(jpeg.length + app1.length);
  out.set(jpeg.subarray(0, 2), 0);
  out.set(app1, 2);
  out.set(jpeg.subarray(2), 2 + app1.length);
  return out;
}

function containsAscii(bytes: Uint8Array, needle: string): boolean {
  return new TextDecoder('latin1').decode(bytes).includes(needle);
}

describe('image-media reference FileProcessor (#933)', () => {
  const getProcessor = async (): Promise<FileProcessor> =>
    await imageMediaProcessor.create(new ProviderSettings('image-media', new Map()), {
      slot: 'MEDIA',
      provider: 'image-media',
      principal: extensionPrincipal(imageMediaProcessor),
      log: createLogger({ component: 'test' }),
    });

  it('strips GPS EXIF bytes and bakes EXIF orientation into JPEG pixels', async () => {
    const processor = await getProcessor();
    const base = encodeBaselineJpeg(makeAsymmetricRgba(16, 8));
    const withExif = injectExifGpsAndOrientation(base, 6); // 90 deg CW -> portrait 8x16
    assert.equal(readJpegExifOrientation(withExif), 6);
    assert.equal(containsAscii(withExif, 'Exif'), true);
    assert.equal(containsAscii(withExif, 'GPS_LAT'), true);

    const res = await processor.sanitize!({ mediaType: 'image/jpeg', bytes: withExif, name: 'photo.jpg' }, { stripExif: true });
    assert.ok(res);
    assert.equal(res.strippedMetadata, true);
    assert.equal(containsAscii(res.bytes, 'Exif'), false);
    assert.equal(containsAscii(res.bytes, 'GPS_LAT'), false);
    // No APP1 marker (0xFF 0xE1) remaining.
    for (let i = 0; i + 1 < res.bytes.length; i++) {
      if (res.bytes[i] === 0xff && res.bytes[i + 1] === 0xe1) {
        assert.fail('sanitized JPEG still contains APP1 marker');
      }
    }
    assert.equal(res.metadata.width, 8);
    assert.equal(res.metadata.height, 16);
    assert.ok(res.metadata.blurhash && res.metadata.blurhash.length >= 6);

    const decoded = decodeBaselineJpeg(res.bytes);
    assert.ok(decoded);
    assert.equal(decoded.width, 8);
    assert.equal(decoded.height, 16);
    // Original red top-left rotated 90 CW lands in top-right (x=6, y=1).
    const idx = (1 * decoded.width + 6) * 4;
    assert.ok(decoded.data[idx]! > 180 && decoded.data[idx + 2]! < 80, `expected red top-right, got rgb(${decoded.data[idx]},${decoded.data[idx + 1]},${decoded.data[idx + 2]})`);
  });

  it('declines formats it cannot strip and oriented JPEGs it cannot decode', async () => {
    const processor = await getProcessor();
    const progressive = encodeBaselineJpeg(makeAsymmetricRgba(16, 8));
    const frame = progressive.findIndex((b, i) => b === 0xff && progressive[i + 1] === 0xc0);
    assert.ok(frame > 0);
    progressive[frame + 1] = 0xc2; // Mark the frame as progressive, outside the baseline decoder.
    for (const file of [
      { mediaType: 'image/webp', bytes: new TextEncoder().encode('RIFF\x10\0\0\0WEBPEXIF\x04\0\0\0GPS!') },
      { mediaType: 'image/gif', bytes: Buffer.from('GIF89a\x01\0\x01\0\0\0\0!\xfe\x03GPS\0;', 'latin1') },
      { mediaType: 'image/jpeg', bytes: injectExifGpsAndOrientation(progressive, 6) },
    ]) {
      assert.equal(await processor.sanitize!(file, { stripExif: true }), null, file.mediaType);
    }
  });

  it('removes metadata after a JPEG scan and declines incomplete streams', async () => {
    const processor = await getProcessor();
    const rgba = makeAsymmetricRgba(8, 8);
    const jpeg = encodeBaselineJpeg(rgba);
    const lateExif = injectExifGpsAndOrientation(new Uint8Array([0xff, 0xd8, 0xff, 0xd9]), 1);
    const bytes = new Uint8Array([...jpeg.subarray(0, -2), ...lateExif.subarray(2)]);
    const result = await processor.sanitize!({ mediaType: 'image/jpeg', bytes }, { stripExif: true });
    assert.equal(result?.strippedMetadata, true);
    assert.deepEqual(result?.bytes, jpeg);
    for (const file of [
      { mediaType: 'image/jpeg', bytes: bytes.subarray(0, -2) },
      { mediaType: 'image/png', bytes: encodePng(rgba).subarray(0, -1) },
    ]) {
      assert.equal(await processor.sanitize!(file, { stripExif: true }), null);
    }
  });

  it('confirms metadata removal for already clean PNG and JPEG images', async () => {
    const processor = await getProcessor();
    const rgba = makeAsymmetricRgba(8, 8);
    for (const file of [
      { mediaType: 'image/png', bytes: encodePng(rgba) },
      { mediaType: 'image/jpeg', bytes: encodeBaselineJpeg(rgba) },
    ]) {
      const result = await processor.sanitize!(file, { stripExif: true });
      assert.equal(result?.strippedMetadata, true, file.mediaType);
      assert.deepEqual(result?.bytes, file.bytes);
    }
  });

  it('computes BlurHash and generates bounded thumbnails for PNG and JPEG', async () => {
    const processor = await getProcessor();
    const png = encodePng(makeAsymmetricRgba(64, 32));
    const meta = await processor.inspect!({ mediaType: 'image/png', bytes: png }, { blurhash: true });
    assert.ok(meta);
    assert.equal(meta.width, 64);
    assert.equal(meta.height, 32);
    assert.ok(meta.blurhash && meta.blurhash.length >= 6);

    const thumb = await processor.preview({ mediaType: 'image/png', bytes: png }, { maxWidth: 16, maxHeight: 16, format: 'jpeg' });
    assert.ok(thumb);
    assert.equal(thumb.mediaType, 'image/jpeg');
    assert.equal(thumb.width, 16);
    assert.equal(thumb.height, 8);
  });

  it('rejects crafted decompression-bomb PNG headers before decode', async () => {
    const processor = await getProcessor();
    const bomb = new Uint8Array(33);
    bomb.set([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a], 0);
    const view = new DataView(bomb.buffer);
    view.setUint32(8, 13, false);
    bomb.set(new TextEncoder().encode('IHDR'), 12);
    view.setUint32(16, 50_000, false);
    view.setUint32(20, 50_000, false);
    await assert.rejects(
      () => processor.sanitize!({ mediaType: 'image/png', bytes: bomb }, { stripExif: true }),
      /maxImagePixels/
    );
  });
});
