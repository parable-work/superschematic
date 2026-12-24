/*
A multipart/form-data body (RFC 7578) read part by part, as Go's
mime/multipart reads one (D81). Request.formData() does not serve: Bun's
reads a file part's media type from its filename's extension, not from the
part's Content-Type, so the Content-Type a route checks would depend on the
runtime. The body is read whole, which the route's body cap bounds before
it is read. Each search stays within the part it reads, so the work is
linear in the body, and a body past Go's ReadForm limits is refused as Go
refuses it: MAX_MULTIPART_PARTS, MAX_MULTIPART_HEADER_LINES and
MAX_MULTIPART_HEADER_BYTES.
*/

/** One part of a multipart body. */
export interface MultipartPart {
  /** The name Content-Disposition gives it. */
  readonly name: string;
  /** Its filename, the part after the last /; undefined for a part that is no file. */
  readonly filename?: string;
  /** Its Content-Type as sent, "" when it has none. */
  readonly contentType: string;
  readonly body: Uint8Array;
}

/** A body that is no multipart/form-data, or one this reader cannot read. */
export class MultipartError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'MultipartError';
  }
}

/** The boundary a multipart/form-data Content-Type names. */
export function multipartBoundary(contentType: string): string {
  const params = parseParams(contentType.slice(contentType.indexOf(';') + 1));
  const boundary = params.get('boundary');
  if (contentType.indexOf(';') < 0 || boundary === undefined || boundary === '' || boundary.length > 70) {
    throw new MultipartError('multipart/form-data without a boundary');
  }
  return boundary;
}

/** The most parts a body may hold, as Go's ReadForm reads at most 1000. */
export const MAX_MULTIPART_PARTS = 1000;
/**
 * The most header lines a body's file parts may hold in all, as Go's
 * ReadForm counts them: a part with more lines than are left is refused,
 * and a file part's lines are taken from what is left.
 */
export const MAX_MULTIPART_HEADER_LINES = 10_000;
/** The most bytes a body's part headers may hold in all, Go's maxMIMEHeaderSize. */
export const MAX_MULTIPART_HEADER_BYTES = 10 << 20;

const encoder = new TextEncoder();
const decoder = new TextDecoder();
const BLANK_LINE = encoder.encode('\r\n\r\n');

/**
 * The first index at or after from, and before before, at which needle
 * starts in haystack, or -1. It reads no byte at or past before plus the
 * needle's length, so a search bounded to a part costs that part alone.
 */
function indexOf(haystack: Uint8Array, needle: Uint8Array, from: number, before = haystack.length): number {
  const window = haystack.subarray(0, Math.min(haystack.length, before + needle.length - 1));
  const first = needle[0]!;
  for (let i = window.indexOf(first, from); i >= 0 && i < before && i + needle.length <= window.length; i = window.indexOf(first, i + 1)) {
    let j = 1;
    while (j < needle.length && window[i + j] === needle[j]) j++;
    if (j === needle.length) return i;
  }
  return -1;
}

/**
 * Reads every part of a multipart body delimited by boundary; a
 * MultipartError when it is no multipart body or holds more than the
 * limits above.
 */
export function parseMultipart(body: Uint8Array, boundary: string): MultipartPart[] {
  const delimiter = encoder.encode(`--${boundary}`);
  const partEnd = encoder.encode(`\r\n--${boundary}`);
  const parts: MultipartPart[] = [];
  let count = 0;
  let headerLinesLeft = MAX_MULTIPART_HEADER_LINES;
  let headerBytesLeft = MAX_MULTIPART_HEADER_BYTES;
  // The first delimiter starts the body or follows the preamble's CRLF.
  let at = indexOf(body, delimiter, 0);
  if (at < 0 || (at > 0 && (body[at - 2] !== 13 || body[at - 1] !== 10))) throw new MultipartError('multipart body without its boundary');
  for (;;) {
    let cursor = at + delimiter.length;
    if (body[cursor] === 45 && body[cursor + 1] === 45) return parts; // the closing delimiter, --boundary--
    // Linear white space may follow a delimiter, then its CRLF.
    while (body[cursor] === 32 || body[cursor] === 9) cursor++;
    if (body[cursor] !== 13 || body[cursor + 1] !== 10) throw new MultipartError('multipart delimiter without its line end');
    cursor += 2;
    if (++count > MAX_MULTIPART_PARTS) throw new MultipartError(`multipart body of more than ${MAX_MULTIPART_PARTS} parts`);
    const next = indexOf(body, partEnd, cursor);
    if (next < 0) throw new MultipartError('multipart body without its closing boundary');
    let lines: string[] = [];
    let content: number;
    if (body[cursor] === 13 && body[cursor + 1] === 10) {
      content = cursor + 2; // a part with no header
    } else {
      // The blank line that ends the headers, looked for within the part
      // and the header bytes left.
      const headersEnd = indexOf(body, BLANK_LINE, cursor, Math.min(next, cursor + headerBytesLeft + 1));
      if (headersEnd < 0) {
        if (next - cursor > headerBytesLeft) throw new MultipartError(`multipart headers of more than ${MAX_MULTIPART_HEADER_BYTES} bytes`);
        throw new MultipartError('multipart part without the end of its headers');
      }
      headerBytesLeft -= headersEnd - cursor;
      lines = decoder.decode(body.subarray(cursor, headersEnd)).split('\r\n');
      content = headersEnd + 4;
    }
    if (lines.length > headerLinesLeft) throw new MultipartError(`multipart headers of more than ${MAX_MULTIPART_HEADER_LINES} lines`);
    const part = partOf(lines);
    if (part) {
      if (part.filename !== undefined) headerLinesLeft -= lines.length;
      parts.push({ ...part, body: body.subarray(content, next) });
    }
    at = next + 2;
  }
}

/** One part of a multipart body read as it arrives (streamMultipart). */
export interface MultipartStreamPart {
  readonly name: string;
  readonly filename?: string;
  readonly contentType: string;
  /** The part's bytes, which the reader takes in order; what it leaves is passed over when the next part is asked for. */
  readonly body: AsyncIterable<Uint8Array>;
}

/**
 * Reads a multipart body part by part as it arrives, holding none of it
 * whole: what an import's file, which may be larger than a request is held
 * in memory for (#820), is read with. It reads what parseMultipart reads,
 * under the same limits on parts and headers, and throws MultipartError for
 * the same bodies, once it reaches what is wrong with one.
 */
export async function* streamMultipart(body: AsyncIterable<Uint8Array>, boundary: string): AsyncGenerator<MultipartStreamPart> {
  const source = body[Symbol.asyncIterator]();
  const delimiter = encoder.encode(`\r\n--${boundary}`);
  // The first delimiter starts the body or follows the preamble's CRLF, so
  // a CRLF before the body makes the two one case.
  let held: Uint8Array = encoder.encode('\r\n');
  let ended = false;
  const more = async (): Promise<boolean> => {
    if (ended) return false;
    const { done, value } = await source.next();
    if (done) {
      ended = true;
      return false;
    }
    const joined = new Uint8Array(held.length + value.length);
    joined.set(held);
    joined.set(value, held.length);
    held = joined;
    return true;
  };
  const need = async (bytes: number, why: string): Promise<void> => {
    while (held.length < bytes) if (!(await more())) throw new MultipartError(why);
  };
  /** The bytes up to the next delimiter, which it passes over. */
  async function* toDelimiter(why: string): AsyncGenerator<Uint8Array> {
    for (;;) {
      const at = indexOf(held, delimiter, 0);
      if (at >= 0) {
        const last = held.subarray(0, at);
        held = held.subarray(at + delimiter.length);
        if (last.length > 0) yield last;
        return;
      }
      // Any of the last bytes may begin the delimiter.
      const sure = held.length - (delimiter.length - 1);
      if (sure > 0) {
        const chunk = held.subarray(0, sure);
        held = held.subarray(sure);
        yield chunk;
      }
      if (!(await more())) throw new MultipartError(why);
    }
  }
  let count = 0;
  let headerLinesLeft = MAX_MULTIPART_HEADER_LINES;
  let headerBytesLeft = MAX_MULTIPART_HEADER_BYTES;
  let preamble = 0;
  for await (const chunk of toDelimiter('multipart body without its boundary')) {
    preamble += chunk.length;
    if (preamble > MAX_MULTIPART_HEADER_BYTES) throw new MultipartError('multipart body without its boundary');
  }
  for (;;) {
    await need(2, 'multipart delimiter without its line end');
    if (held[0] === 45 && held[1] === 45) return; // the closing delimiter, --boundary--
    let cursor = 0;
    for (;;) {
      await need(cursor + 2, 'multipart delimiter without its line end');
      if (held[cursor] !== 32 && held[cursor] !== 9) break;
      if (++cursor > MAX_MULTIPART_HEADER_BYTES) throw new MultipartError('multipart delimiter without its line end');
    }
    if (held[cursor] !== 13 || held[cursor + 1] !== 10) throw new MultipartError('multipart delimiter without its line end');
    // The headers end with a blank line, which begins with this CRLF when
    // there are none.
    held = held.subarray(cursor);
    if (++count > MAX_MULTIPART_PARTS) throw new MultipartError(`multipart body of more than ${MAX_MULTIPART_PARTS} parts`);
    let end: number;
    while ((end = indexOf(held, BLANK_LINE, 0)) < 0) {
      if (held.length > headerBytesLeft + 6) throw new MultipartError(`multipart headers of more than ${MAX_MULTIPART_HEADER_BYTES} bytes`);
      if (!(await more())) throw new MultipartError('multipart part without the end of its headers');
    }
    const lines = end === 0 ? [] : decoder.decode(held.subarray(2, end)).split('\r\n');
    headerBytesLeft -= end;
    if (headerBytesLeft < 0) throw new MultipartError(`multipart headers of more than ${MAX_MULTIPART_HEADER_BYTES} bytes`);
    if (lines.length > headerLinesLeft) throw new MultipartError(`multipart headers of more than ${MAX_MULTIPART_HEADER_LINES} lines`);
    // The CRLF of the blank line may begin the delimiter of an empty part.
    held = held.subarray(end + 2);
    const content = toDelimiter('multipart body without its closing boundary');
    const part = partOf(lines);
    if (part) {
      if (part.filename !== undefined) headerLinesLeft -= lines.length;
      yield { ...part, body: afterLineEnd(content) };
    }
    // What the reader left of the part. A generator that ended answers so.
    for (let step = await content.next(); !step.done; step = await content.next());
  }
}

/** A part's bytes after the line end its headers' blank line ends with. */
async function* afterLineEnd(content: AsyncGenerator<Uint8Array>): AsyncGenerator<Uint8Array> {
  let skip = 2;
  // Stepped by hand: a for await that is left early would end content.
  for (let step = await content.next(); !step.done; step = await content.next()) {
    const chunk = step.value;
    const from = Math.min(skip, chunk.length);
    skip -= from;
    if (from < chunk.length) yield chunk.subarray(from);
  }
}

/** The name, filename and Content-Type a part's header lines give it, or undefined for no form-data part. */
function partOf(lines: readonly string[]): { name: string; filename?: string; contentType: string } | undefined {
  const headers = new Map<string, string>();
  for (const line of lines) {
    const colon = line.indexOf(':');
    if (colon > 0) headers.set(line.slice(0, colon).trim().toLowerCase(), line.slice(colon + 1).trim());
  }
  const disposition = headers.get('content-disposition') ?? '';
  const params = parseParams(disposition.slice(disposition.indexOf(';') + 1));
  if (disposition.split(';', 1)[0]!.trim().toLowerCase() !== 'form-data' || !params.has('name')) return undefined;
  const filename = fileName(params.get('filename*') ?? params.get('filename'));
  return { name: params.get('name')!, ...(filename !== undefined ? { filename } : {}), contentType: headers.get('content-type') ?? '' };
}

/** A part's filename without its directory, as Go's Part.FileName reads it; undefined for none. */
function fileName(raw: string | undefined): string | undefined {
  if (raw === undefined || raw === '') return undefined;
  const base = raw.replace(/\/+$/u, '');
  const name = base.slice(base.lastIndexOf('/') + 1);
  return name === '' || name === '.' ? undefined : name;
}

/**
 * Header parameters, `; key=value` or `; key="quoted \"value\""`, keys
 * lowercased; a key*=charset''value one (RFC 8187) is decoded under key*.
 */
function parseParams(text: string): Map<string, string> {
  const params = new Map<string, string>();
  const pattern = /\s*([^\s=;]+)\s*=\s*(?:"((?:[^"\\]|\\.)*)"|([^;]*))\s*(?:;|$)/gsu;
  for (const match of text.matchAll(pattern)) {
    const key = match[1]!.toLowerCase();
    let value = match[2] !== undefined ? match[2].replace(/\\(.)/gsu, '$1') : match[3]!.trim();
    if (key.endsWith('*')) {
      const encoded = /^([^']*)'[^']*'(.*)$/su.exec(value);
      if (!encoded || encoded[1]!.toLowerCase() !== 'utf-8') continue;
      try {
        value = decodeURIComponent(encoded[2]!);
      } catch {
        continue;
      }
    }
    if (!params.has(key)) params.set(key, value);
  }
  return params;
}
