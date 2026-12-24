import { readFileSync } from 'node:fs';
import { describe, expect, test } from 'bun:test';
import { ImportFileError, ImportFileReader, ImportParts, importFormatOf, importPartOf, type ImportFileLimits, type ImportFormat, type ImportRecord } from './import-file.js';
import { parseMultipart, streamMultipart } from './multipart.js';

interface FileCase {
  readonly name: string;
  readonly format: ImportFormat;
  readonly text?: string;
  readonly base64?: string;
  readonly limits?: ImportFileLimits;
  readonly columns?: string[];
  readonly records?: ImportRecord[];
  readonly refused?: { readonly validator: string; readonly message: string };
}

// The Go and Rust runtimes read the same files (import_files_parity.json).
const corpus = JSON.parse(readFileSync(new URL('../../testdata/import_files_parity.json', import.meta.url), 'utf8')) as { limits: ImportFileLimits; files: FileCase[] };

describe('ImportFileReader', () => {
  for (const file of corpus.files) {
    for (const size of [1, 3, 1 << 16]) {
      test(`${file.name}, ${size} bytes at a time`, () => {
        const bytes = file.base64 === undefined ? new TextEncoder().encode(file.text!) : Uint8Array.from(Buffer.from(file.base64, 'base64'));
        const reader = new ImportFileReader(file.format, file.limits ?? corpus.limits);
        const records: ImportRecord[] = [];
        let refused: unknown;
        try {
          for (let at = 0; at < bytes.length; at += size) records.push(...reader.read(bytes.subarray(at, at + size)));
          records.push(...reader.close());
        } catch (error) {
          if (!(error instanceof ImportFileError)) throw error;
          refused = { validator: error.validator, message: error.message };
        }
        if (file.refused) {
          expect(refused).toEqual(file.refused);
          return;
        }
        expect(refused).toBeUndefined();
        expect(records).toEqual(file.records!);
        expect(reader.columns).toEqual(file.columns!);
        expect(reader.lines).toBe(records.length);
      });
    }
  }

  test('parts hold every record, each with the header', () => {
    const parts = new ImportParts();
    const kept: Uint8Array[] = [];
    for (let n = 2; n < 1303; n++) {
      const full = parts.add({ n, c: [String(n)] }, ['a']);
      if (full) kept.push(full);
    }
    const rest = parts.take();
    if (rest) kept.push(rest);
    const read = kept.map(part => importPartOf(new TextDecoder().decode(part)));
    expect(read.map(part => part.records.length)).toEqual([500, 500, 301]);
    expect(read.every(part => part.header[0] === 'a')).toBe(true);
    expect(read.flatMap(part => part.records.map(record => record.n))).toEqual(Array.from({ length: 1301 }, (_, i) => i + 2));
  });

  test('a format is the one the name says', () => {
    expect(['a.CSV', 'b.ndjson', 'c.jsonl', 'd.xlsx', 'csv'].map(importFormatOf)).toEqual(['csv', 'ndjson', 'ndjson', undefined, undefined]);
  });
});

describe('streamMultipart', () => {
  const body = [
    'a preamble', '--b', 'Content-Disposition: form-data; name="data"', '', '{"x":1}', '--b  ',
    'Content-Disposition: form-data; name="file"; filename="dir/a.csv"', 'Content-Type: text/csv', '', 'a,b\r\n--not\r\n-', '--b', 'X-Other: 1', '', 'passed over',
    '--b', 'Content-Disposition: form-data; name="empty"; filename="e"', '', '', '--b--', 'an epilogue',
  ].join('\r\n');

  test('reads what parseMultipart reads, however the bytes arrive', async () => {
    const bytes = new TextEncoder().encode(body);
    const whole = parseMultipart(bytes, 'b').map(part => ({ ...part, body: new TextDecoder().decode(part.body) }));
    expect(whole.map(part => part.name)).toEqual(['data', 'file', 'empty']);
    for (const size of [1, 2, 7, 1000]) {
      const read: unknown[] = [];
      for await (const part of streamMultipart(chunks(bytes, size), 'b')) {
        const decoder = new TextDecoder();
        let text = '';
        for await (const chunk of part.body) text += decoder.decode(chunk, { stream: true });
        read.push({ ...part, body: text });
      }
      expect(read).toEqual(whole);
    }
  });

  test('passes over a part its reader leaves', async () => {
    const names: string[] = [];
    for await (const part of streamMultipart(chunks(new TextEncoder().encode(body), 5), 'b')) {
      names.push(part.name);
      for await (const _ of part.body) break;
    }
    expect(names).toEqual(['data', 'file', 'empty']);
  });

  test('refuses a body cut short', async () => {
    const bytes = new TextEncoder().encode(body.slice(0, 160));
    await expect(
      (async () => {
        for await (const part of streamMultipart(chunks(bytes, 9), 'b')) for await (const _ of part.body);
      })()
    ).rejects.toThrow('multipart');
  });
});

async function* chunks(bytes: Uint8Array, size: number): AsyncGenerator<Uint8Array> {
  for (let at = 0; at < bytes.length; at += size) yield bytes.subarray(at, at + size);
}
