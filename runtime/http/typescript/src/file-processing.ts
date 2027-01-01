import { contentObjectName, ObjectNotFoundError, type Bucket, type ContentBucket } from './bucket.js';
import { createLogger, type Logger } from './logger.js';
import { DEFAULT_MAX_IMAGE_PIXELS, readImageDimensions, sniffMediaType } from './media-sniff.js';
import { readsMediaType, stripMetadata, type FileProcessor, type PreviewOptions } from './providers/files.js';
import type { Providers } from './providers/registry.js';
import { readCapped } from './read-capped.js';
import {
  derivativeObjectOf,
  previewObjectOf,
  type Attachment,
  type AttachmentDerivative,
  type Attachments,
  type AttachmentsBucket,
  type FinishProcessingInput,
  type PendingFile,
} from './rowfeatures.js';
import { currentTenant, isSystemBypass, restoreWorkerTenantContext, withSystemBypass, withTenant } from './tenancy.js';

/*
The file processor's wiring (D154, D159, #702): attachments' pending and
processed are its seam. An upload's complete asks its text (extraction
pending), and a file's first view asks its preview (preview pending).
processFiles takes what is pending, oldest first, reads each object's bytes
from the bucket, and hands them to the file processors the environment's
files slots name, in slot order, the first that reads the media type and
answers: extractText's text is recorded as the file's extractedText on
every file that names the object, which search's triggers hear and index
with its row (D155); preview's image is put beside the object, at
previewObjectOf, and recorded as the file's preview. A file no processor
reads, one past maxBytes, one whose object is gone, and one a processor
throws on is recorded failed, so it is not asked again, and the reason is
logged without the file's bytes or text.

It runs within its caller's invocation: a job's or a worker's, or an
operation's after a write. Each slot's provider runs as its own principal
(D159), and the ORM it is given writes as its caller.

With tenancy, a pass with a tenant active takes that tenant's files. A
pass with none, as a job's is, reads every tenant's pending files under
the system bypass and records each file's result inside that file's
tenant (#1080).
*/

/** What processFiles reads and writes. */
export interface FileProcessingOptions {
  /** An ORM, or a transaction, whose database declares @attachments. */
  readonly orm: { readonly attachments: Attachments };
  /** The providers the environment configures: every files slot it fills is asked, in slot order. */
  readonly providers: Providers;
  /** The bucket the attachments' objects are in, which a preview is put in too. */
  readonly bucket: Bucket;
  readonly log?: Logger;
  /** How large a preview may be: 320 by 160 unless set. */
  readonly preview?: PreviewOptions;
  /** The largest object read, in bytes: 25 MiB unless set. A larger one is recorded failed. */
  readonly maxBytes?: number;
}

/** What one pass of processFiles did. */
export interface FileProcessingRun {
  /** Objects whose text was recorded. */
  readonly extracted: number;
  /** Objects whose preview was put and recorded. */
  readonly previewed: number;
  /** Objects recorded failed, of either kind. */
  readonly failed: number;
}

/** The largest object processFiles reads unless set: 25 MiB. */
export const DEFAULT_PROCESS_MAX_BYTES = 25 * 1024 * 1024;

/** How many objects of each kind one pass takes unless set. */
export const DEFAULT_PROCESS_LIMIT = 20;

/** Why an object was not processed, for the log and the failed record. */
class Unprocessable extends Error {}

/**
 * One pass over what is pending: up to limit objects whose text has yet to
 * be extracted, then up to limit whose preview has yet to be made.
 */
export async function processFiles(options: FileProcessingOptions, run: { readonly limit?: number } = {}): Promise<FileProcessingRun> {
  const log = options.log ?? createLogger({ component: 'files' });
  const limit = run.limit ?? DEFAULT_PROCESS_LIMIT;
  const maxBytes = options.maxBytes ?? DEFAULT_PROCESS_MAX_BYTES;
  const slots = options.providers.configured('files').map(c => c.slot);
  let extracted = 0;
  let previewed = 0;
  let failed = 0;
  const processors = async (mediaType: string): Promise<FileProcessor[]> => {
    const out: FileProcessor[] = [];
    for (const slot of slots) {
      const processor = await options.providers.files(slot);
      if (readsMediaType(processor.mediaTypes, mediaType)) out.push(processor);
    }
    return out;
  };
  // With no tenant active, every tenant's files are read under the system
  // bypass, and each file is processed, and its result recorded, inside its
  // own tenant (#1080).
  const everyTenant = currentTenant() === undefined && !isSystemBypass();
  const pending = (kind: 'extraction' | 'preview'): Promise<PendingFile[]> =>
    everyTenant ? withSystemBypass(() => options.orm.attachments.pending(kind, { limit })) : options.orm.attachments.pending(kind, { limit });
  const within = <T>(file: PendingFile, fn: () => Promise<T>): Promise<T> =>
    file.tenantId !== undefined ? withTenant(restoreWorkerTenantContext(file.tenantId), fn) : everyTenant ? withSystemBypass(fn) : fn();
  const one = async (kind: 'extraction' | 'preview', file: PendingFile): Promise<void> => {
    const at = { objectKey: file.objectKey, mediaType: file.mediaType, kind };
    try {
      const readers = await processors(file.mediaType);
      if (readers.length === 0) throw new Unprocessable(`no files slot of the environment reads ${file.mediaType}`);
      const bytes = await readObject(options.bucket, file.objectKey, maxBytes);
      const input = { mediaType: file.mediaType, bytes };
      if (kind === 'extraction') {
        let text: string | undefined;
        for (const processor of readers) {
          const answer = await processor.extractText(input);
          if (answer) {
            text = answer.text;
            break;
          }
        }
        if (text === undefined) throw new Unprocessable(`no file processor extracts the text of ${file.mediaType}`);
        await options.orm.attachments.processed({ objectKey: file.objectKey, extraction: { state: 'done', text } });
        extracted++;
      } else {
        let made: { mediaType: string; bytes: Uint8Array } | undefined;
        for (const processor of readers) {
          const answer = await processor.preview(input, options.preview ?? { maxWidth: 320, maxHeight: 160 });
          if (answer) {
            made = answer;
            break;
          }
        }
        if (made === undefined) throw new Unprocessable(`no file processor previews ${file.mediaType}`);
        const object = previewObjectOf(file.objectKey);
        await options.bucket.put(object, made.bytes, { contentType: made.mediaType });
        await options.orm.attachments.processed({ objectKey: file.objectKey, preview: { state: 'done', object } });
        previewed++;
      }
    } catch (error) {
      const reason = error instanceof Unprocessable ? error.message : error instanceof Error ? error.message : String(error);
      log.warn('a file was not processed', { ...at, reason });
      await options.orm.attachments.processed(kind === 'extraction' ? { objectKey: file.objectKey, extraction: { state: 'failed' } } : { objectKey: file.objectKey, preview: { state: 'failed' } });
      failed++;
    }
  };
  for (const kind of ['extraction', 'preview'] as const) {
    for (const file of await pending(kind)) await within(file, () => one(kind, file));
  }
  return { extracted, previewed, failed };
}

/** A message from an @attachments derivatives.queue (#933). */
export interface ProcessAttachmentMessage {
  readonly tableName: string;
  readonly attachmentId: string;
  readonly objectKey: string;
  readonly mediaType: string;
}

/** Options for processAttachment (#933). */
export interface ProcessAttachmentOptions {
  readonly orm: { readonly attachments: Attachments };
  readonly bucket: AttachmentsBucket;
  readonly providers?: Providers;
  readonly processor?: FileProcessor;
  readonly processors?: readonly FileProcessor[];
  readonly log?: Logger;
  readonly maxBytes?: number;
}

function isContentBucketLike(bucket: AttachmentsBucket): bucket is ContentBucket {
  return 'raw' in bucket && typeof bucket.has === 'function';
}

/**
 * Processes one message from an @attachments derivatives.queue (#933):
 * runs sanitization, computes BlurHash/dimensions, generates
 * declarative thumbnail derivatives, and transitions the attachment from
 * processing to ready (or failed on unrecoverable error).
 */
export async function processAttachment(message: ProcessAttachmentMessage, options: ProcessAttachmentOptions): Promise<Attachment> {
  const log = options.log ?? createLogger({ component: 'files' });
  const maxBytes = options.maxBytes ?? DEFAULT_PROCESS_MAX_BYTES;
  const rawBucket = isContentBucketLike(options.bucket) ? options.bucket.raw : options.bucket;
  const content = isContentBucketLike(options.bucket) ? options.bucket : undefined;
  const holder = options.orm.attachments.holder?.(message.tableName);
  const finish = options.orm.attachments.finishProcessing;
  if (!finish) {
    throw new Error('processAttachment: attachments implementation does not expose finishProcessing');
  }

  const processorsList: FileProcessor[] = [];
  if (options.processor) processorsList.push(options.processor);
  if (options.processors) processorsList.push(...options.processors);
  if (options.providers) {
    for (const c of options.providers.configured('files')) {
      processorsList.push(await options.providers.files(c.slot));
    }
  }
  const readers = processorsList.filter(p => readsMediaType(p.mediaTypes, message.mediaType));

  let outcome: FinishProcessingInput;
  try {
    const bytes = await readObject(rawBucket, message.objectKey, maxBytes);
    const sniffed = sniffMediaType(bytes);
    const dims = readImageDimensions(bytes);
    const maxPixels = holder?.sanitize?.maxImagePixels ?? (holder?.sanitize ? DEFAULT_MAX_IMAGE_PIXELS : undefined);
    if (dims && maxPixels !== undefined && BigInt(dims.width) * BigInt(dims.height) > BigInt(maxPixels)) {
      throw new Unprocessable(`image dimensions ${dims.width}x${dims.height} exceed maxImagePixels ${maxPixels}`);
    }

    let finalObjectKey = message.objectKey;
    let finalMediaType = message.mediaType;
    let finalSize = bytes.byteLength;
    let finalHash: string | undefined;
    let workingBytes = bytes;
    let width = dims?.width;
    let height = dims?.height;
    let blurhash: string | undefined;
    let sanitized = false;

    if (holder?.sanitize?.stripExif) {
      const sanResult = await stripMetadata(
        readers,
        { mediaType: finalMediaType, bytes: workingBytes },
        { canonicalizeMp4: holder.sanitize.canonicalizeMp4, maxImagePixels: maxPixels },
      );
      if (!sanResult) {
        throw new Unprocessable(`no file processor sanitizes ${finalMediaType}`);
      }
      const newKey = content ? contentObjectName(sanResult.sha256) : `attachments/${crypto.randomUUID()}`;
      if (finalObjectKey !== newKey) {
        await rawBucket.put(newKey, sanResult.bytes, { contentType: sanResult.mediaType, ifAbsent: true });
      }
      finalObjectKey = newKey;
      finalMediaType = sanResult.mediaType;
      finalSize = sanResult.bytes.byteLength;
      finalHash = sanResult.sha256;
      workingBytes = sanResult.bytes;
      sanitized = true;
      if (sanResult.metadata.width !== undefined) width = sanResult.metadata.width;
      if (sanResult.metadata.height !== undefined) height = sanResult.metadata.height;
      if (sanResult.metadata.blurhash !== undefined) blurhash = sanResult.metadata.blurhash;
    }

    if (holder?.derivatives?.blurhash && blurhash === undefined) {
      for (const p of readers) {
        if (!p.inspect) continue;
        const meta = await p.inspect({ mediaType: finalMediaType, bytes: workingBytes }, { blurhash: true });
        if (meta) {
          if (meta.width !== undefined) width = meta.width;
          if (meta.height !== undefined) height = meta.height;
          if (meta.blurhash !== undefined) blurhash = meta.blurhash;
          break;
        }
      }
    }

    let derivatives: Record<string, AttachmentDerivative> | undefined;
    if (holder?.derivatives?.thumbnails && holder.derivatives.thumbnails.length > 0) {
      const made: Record<string, AttachmentDerivative> = {};
      for (const thumb of holder.derivatives.thumbnails) {
        for (const p of readers) {
          const preview = await p.preview(
            { mediaType: finalMediaType, bytes: workingBytes },
            { maxWidth: thumb.maxWidth, maxHeight: thumb.maxHeight, format: thumb.format }
          );
          if (preview) {
            const key = derivativeObjectOf(finalObjectKey, thumb.name, thumb.format);
            await rawBucket.put(key, preview.bytes, { contentType: preview.mediaType });
            made[thumb.name] = {
              key,
              width: preview.width,
              height: preview.height,
              mediaType: preview.mediaType,
              size: preview.bytes.byteLength,
            };
            break;
          }
        }
      }
      if (Object.keys(made).length > 0) derivatives = made;
    }

    outcome = {
      table: message.tableName,
      id: message.attachmentId,
      state: 'ready',
      objectKey: finalObjectKey,
      mediaType: finalMediaType,
      size: finalSize,
      ...(finalHash !== undefined ? { contentHash: finalHash } : {}),
      sniffedMediaType: sniffed,
      ...(width !== undefined ? { width } : {}),
      ...(height !== undefined ? { height } : {}),
      ...(blurhash !== undefined ? { blurhash } : {}),
      sanitized,
      ...(derivatives ? { derivatives } : {}),
    };
  } catch (error) {
    const reason = error instanceof Error ? error.message : String(error);
    log.warn('attachment processing failed', { tableName: message.tableName, attachmentId: message.attachmentId, objectKey: message.objectKey, reason });
    outcome = { table: message.tableName, id: message.attachmentId, state: 'failed' };
  }
  // A stale message must never delete a newer upload. Only release bytes
  // after the row transition succeeds and the last live reference is gone.
  const file = await finish(outcome);
  if (holder?.sanitize?.stripExif && outcome.objectKey !== message.objectKey) {
    try {
      if (await options.orm.attachments.objectRefs?.(message.objectKey) === 0) {
        await rawBucket.delete(message.objectKey);
      }
    } catch (error) {
      if (!(error instanceof ObjectNotFoundError)) {
        log.warn('attachment source cleanup failed', { objectKey: message.objectKey, reason: String(error) });
      }
    }
  }
  return file;
}

/** The bytes of the object name, refused past maxBytes or when it is gone. */
async function readObject(bucket: Bucket, name: string, maxBytes: number): Promise<Uint8Array> {
  let read;
  try {
    read = await bucket.get(name);
  } catch (error) {
    if (error instanceof ObjectNotFoundError) throw new Unprocessable(`object ${name} is gone`);
    throw error;
  }
  if (read.object.size > maxBytes) {
    await read.body.cancel().catch(() => undefined);
    throw new Unprocessable(`object ${name} holds ${read.object.size} bytes, more than the ${maxBytes} a pass reads`);
  }
  const bytes = await readCapped(read.body, maxBytes);
  if (!bytes) throw new Unprocessable(`object ${name} holds more than the ${maxBytes} bytes a pass reads`);
  return bytes;
}
