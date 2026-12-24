/*
The file of an import (#820), read as it arrives and kept in parts.

A file is CSV (RFC 4180: a header row, then a record a row, a cell quoted
when it holds a comma, a quote or a line end) or NDJSON (an object a line,
as a generated export writes them), in UTF-8, with or without a byte order
mark. ImportFileReader takes it a chunk at a time and hands out its records,
so no more than a record and a part of the file is held at once, and refuses
a file it cannot read, one with a byte of another encoding, and one past the
importer's limits, naming the line. A record it can tell apart and not read,
one of too many cells or that is no JSON object, is a record with why: its
line is refused, and the ones after it go on.

A part is what the worker reads: a line of the file's header, then a line a
record, with the number the record's first line has in the file. The Go and
Rust runtimes write and read the same parts, and testdata/import_files_parity.json
holds the files the three are tested with.
*/

/** What a file may hold (importplan.Importer). */
export interface ImportFileLimits {
  readonly maxBytes: number;
  readonly maxLines: number;
  readonly maxLineBytes: number;
}

/** The most columns a file may name. */
export const MAX_IMPORT_COLUMNS = 1000;

/** A record of the file: its line, and its cells in the header's order, the object it is, or why it is refused. */
export interface ImportRecord {
  readonly n: number;
  readonly c?: readonly string[];
  readonly o?: Readonly<Record<string, unknown>>;
  readonly e?: string;
}

/** Why a file is refused: a rule and a message, at the input's file member. */
export class ImportFileError extends Error {
  constructor(
    readonly validator: string,
    message: string
  ) {
    super(message);
    this.name = 'ImportFileError';
  }
}

export type ImportFormat = 'csv' | 'ndjson';

/** The format a file's name says, or undefined. */
export function importFormatOf(fileName: string): ImportFormat | undefined {
  const name = fileName.toLowerCase();
  if (name.endsWith('.csv')) return 'csv';
  if (name.endsWith('.ndjson') || name.endsWith('.jsonl')) return 'ndjson';
  return undefined;
}

const LF = 10;
const CR = 13;
const QUOTE = 34;
const COMMA = 44;
const MARK = Uint8Array.of(0xef, 0xbb, 0xbf);

/** Where the reader is in a CSV record: at a cell's start, in a bare cell, in a quoted one, or past a quote in one. */
const enum At {
  Start,
  Bare,
  Quoted,
  Quote,
  /** Past a closing quote's carriage return, which only a line end follows. */
  Return,
}

/** Reads a file a chunk at a time. */
export class ImportFileReader {
  /** A CSV file's columns, once its header is read; for NDJSON, each member its objects name, in the order met. */
  readonly columns: string[] = [];
  /** How many records the file holds, its header aside. */
  lines = 0;
  /** How many bytes it holds. */
  bytes = 0;

  private readonly decoder = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true });
  private readonly named = new Set<string>();
  private record = new Uint8Array(1024);
  private length = 0;
  private at: At = At.Start;
  /** The line the next byte is on, and the one the record began on. */
  private line = 1;
  private began = 1;
  private header = false;
  /** How much of a byte order mark the file has begun with. */
  private mark = 0;
  private ended = false;

  constructor(
    readonly format: ImportFormat,
    private readonly limits: ImportFileLimits
  ) {}

  /** Takes the next bytes, and answers the records that end in them. */
  *read(chunk: Uint8Array): Generator<ImportRecord> {
    this.bytes += chunk.length;
    if (this.bytes > this.limits.maxBytes) throw new ImportFileError('uploadMaxBytes', `file is over the ${this.limits.maxBytes} bytes allowed`);
    for (const byte of chunk) {
      // A byte order mark says how the file is written, and is none of it.
      if (this.mark < MARK.length) {
        if (byte === MARK[this.mark]) {
          this.mark++;
          continue;
        }
        for (const held of MARK.subarray(0, this.mark)) this.keep(held);
        this.mark = MARK.length;
      }
      if (byte === LF && this.at !== At.Quoted) {
        yield* this.end();
        this.line++;
        this.began = this.line;
      } else {
        this.keep(byte);
      }
    }
  }

  private keep(byte: number): void {
    if (byte === 0) throw new ImportFileError('importText', `line ${this.line} is not UTF-8 text`);
    if (this.format === 'csv') this.step(byte);
    if (byte === LF) this.line++;
    if (this.length === this.limits.maxLineBytes) throw new ImportFileError('importMaxLineBytes', `line ${this.began} is over the ${this.limits.maxLineBytes} bytes allowed`);
    if (this.length === this.record.length) {
      const grown = new Uint8Array(this.record.length * 2);
      grown.set(this.record);
      this.record = grown;
    }
    this.record[this.length++] = byte;
  }

  /** Ends the file, and answers its last record. */
  *close(): Generator<ImportRecord> {
    if (this.mark < MARK.length) for (const held of MARK.subarray(0, this.mark)) this.keep(held);
    if (this.at === At.Quoted) throw new ImportFileError('importCsv', `line ${this.began} opens a quote that is not closed`);
    yield* this.end();
    if (this.format === 'csv' && !this.header) throw new ImportFileError('importHeader', 'the file has no header row');
  }

  private step(byte: number): void {
    switch (this.at) {
      case At.Start:
        this.at = byte === QUOTE ? At.Quoted : byte === COMMA ? At.Start : At.Bare;
        return;
      case At.Bare:
        if (byte === COMMA) this.at = At.Start;
        return;
      case At.Quoted:
        if (byte === QUOTE) this.at = At.Quote;
        return;
      case At.Quote:
        if (byte === QUOTE) this.at = At.Quoted;
        else if (byte === COMMA) this.at = At.Start;
        else if (byte === CR) this.at = At.Return;
        else throw this.afterQuote();
        return;
      case At.Return:
        throw this.afterQuote();
    }
  }

  private afterQuote(): ImportFileError {
    return new ImportFileError('importCsv', `line ${this.began} has text after a closing quote`);
  }

  /** The record that ends here. */
  private *end(): Generator<ImportRecord> {
    let bytes = this.record.subarray(0, this.length);
    const n = this.began;
    this.length = 0;
    this.at = At.Start;
    if (bytes.length > 0 && bytes[bytes.length - 1] === CR) bytes = bytes.subarray(0, -1);
    let text: string;
    try {
      text = this.decoder.decode(bytes);
    } catch {
      throw new ImportFileError('importText', `line ${n} is not UTF-8 text`);
    }
    if (text === '' || (this.format === 'ndjson' && text.trim() === '')) return;
    if (this.format === 'csv' && !this.header) {
      this.header = true;
      this.names(cellsOf(text));
      return;
    }
    const record = this.format === 'csv' ? this.cells(n, text) : this.object(n, text);
    if (record === undefined) return;
    if (++this.lines > this.limits.maxLines) throw new ImportFileError('importMaxLines', `file holds more than the ${this.limits.maxLines} lines allowed`);
    yield record;
  }

  private names(cells: readonly string[]): void {
    if (cells.length > MAX_IMPORT_COLUMNS) throw new ImportFileError('importHeader', `the header names more than the ${MAX_IMPORT_COLUMNS} columns allowed`);
    cells.forEach((cell, i) => {
      const name = cell.trim();
      if (name === '') throw new ImportFileError('importHeader', `column ${i + 1} of the header has no name`);
      if (this.named.has(name)) throw new ImportFileError('importHeader', `the header names ${JSON.stringify(name)} twice`);
      this.named.add(name);
      this.columns.push(name);
    });
  }

  private cells(n: number, text: string): ImportRecord {
    const cells = cellsOf(text);
    if (cells.length !== this.columns.length) return { n, e: `the line has ${cells.length} cells, and the header ${this.columns.length}` };
    return { n, c: cells };
  }

  private object(n: number, text: string): ImportRecord | undefined {
    let value: unknown;
    try {
      value = JSON.parse(text);
    } catch {
      value = undefined;
    }
    if (this.ended) throw new ImportFileError('importEnd', `line ${n} follows the line that ends the file`);
    if (value === null || typeof value !== 'object' || Array.isArray(value)) return { n, e: 'the line is no JSON object' };
    const object = value as Record<string, unknown>;
    const names = Object.keys(object);
    if (names.length === 1 && names[0] === '$error') throw new ImportFileError('importEnd', 'the file ends in an error: the export that wrote it did not finish');
    if (names.length === 1 && names[0] === '$end') {
      const rows = (object.$end as { rows?: unknown } | null)?.rows;
      if (rows !== this.lines) throw new ImportFileError('importEnd', `the file says it holds ${typeof rows === 'number' ? rows : 'an unknown number of'} rows, and holds ${this.lines}`);
      this.ended = true;
      return undefined;
    }
    for (const name of names) {
      if (this.named.has(name)) continue;
      if (this.columns.length === MAX_IMPORT_COLUMNS) throw new ImportFileError('importHeader', `the file names more than the ${MAX_IMPORT_COLUMNS} columns allowed`);
      this.named.add(name);
      this.columns.push(name);
    }
    return { n, o: object };
  }
}

/** A record's cells. Its quotes are whole: the reader checked them. */
function cellsOf(text: string): string[] {
  const cells: string[] = [];
  let at = 0;
  for (;;) {
    if (text[at] === '"') {
      let cell = '';
      at++;
      for (;;) {
        const close = text.indexOf('"', at);
        if (close < 0) return [...cells, cell + text.slice(at)];
        cell += text.slice(at, close);
        at = close + 1;
        if (text[at] !== '"') break;
        cell += '"';
        at++;
      }
      cells.push(cell);
    } else {
      const comma = text.indexOf(',', at);
      if (comma < 0) return [...cells, text.slice(at)];
      cells.push(text.slice(at, comma));
      at = comma;
    }
    if (at >= text.length) return cells;
    at++;
  }
}

/** How many records and how many bytes a part holds at most, a record of more bytes being one of its own. */
export const IMPORT_PART_LINES = 500;
export const IMPORT_PART_BYTES = 1 << 20;

/** Gathers a file's records into parts. */
export class ImportParts {
  private readonly encoder = new TextEncoder();
  private lines: string[] = [];
  private bytes = 0;

  /** Adds a record, and answers the part it fills. header is the file's columns, empty for NDJSON, whose objects name theirs. */
  add(record: ImportRecord, header: readonly string[]): Uint8Array | undefined {
    if (this.lines.length === 0) this.lines.push(JSON.stringify({ header }));
    const line = JSON.stringify(record);
    this.lines.push(line);
    this.bytes += line.length;
    return this.lines.length > IMPORT_PART_LINES || this.bytes >= IMPORT_PART_BYTES ? this.take() : undefined;
  }

  /** The part gathered so far, or undefined for none. */
  take(): Uint8Array | undefined {
    if (this.lines.length === 0) return undefined;
    const part = this.encoder.encode(this.lines.join('\n') + '\n');
    this.lines = [];
    this.bytes = 0;
    return part;
  }
}

/** A part as the worker reads it: each record's line, and the values of the file's columns, a CSV cell's still text. */
export function importPartOf(text: string): { readonly header: readonly string[]; readonly records: readonly ImportRecord[] } {
  const lines = text.split('\n').filter(line => line !== '');
  const { header } = JSON.parse(lines[0] ?? '{"header":[]}') as { header: string[] };
  return { header, records: lines.slice(1).map(line => JSON.parse(line) as ImportRecord) };
}
