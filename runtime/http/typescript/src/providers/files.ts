/*
The file processor (D159): what attachments (D154) and search (D155) call
on a stored file. It extracts the file's text and makes a preview, an
image a list shows in place of the file. A processor names the media types
it reads; for any other it answers null, and core tries the next one.
*/

/** A file to process: its bytes and what they are. */
export interface FileInput {
  readonly mediaType: string;
  readonly bytes: Uint8Array;
  readonly name?: string;
}

/** A file's text. */
export interface ExtractedText {
  readonly text: string;
  /** The pages it came from, for a paged document. */
  readonly pages?: number;
  /** Whether the text stops short of the file's. */
  readonly truncated?: boolean;
  /** True when a paged document yielded too little text (e.g. a scanned PDF) and should be inspected via vision. */
  readonly needsVision?: boolean;
}

/** Supported output formats for thumbnail / preview generation (#933). */
export type PreviewFormat = 'webp' | 'jpeg' | 'png';

/** How large a preview may be. */
export interface PreviewOptions {
  readonly maxWidth?: number;
  readonly maxHeight?: number;
  readonly format?: PreviewFormat;
}

/** A preview: an image's bytes and what they are. */
export interface Preview {
  readonly mediaType: string;
  readonly bytes: Uint8Array;
  readonly width: number;
  readonly height: number;
}

/** Media metadata extracted from a file without mutating its bytes (#933). */
export interface MediaMetadata {
  readonly sniffedMediaType: string;
  readonly width?: number;
  readonly height?: number;
  readonly durationMs?: number;
  readonly blurhash?: string;
}

/** Options for FileProcessor.sanitize (#933). */
export interface SanitizeOptions {
  readonly stripExif?: boolean;
  readonly canonicalizeMp4?: boolean;
  readonly maxImagePixels?: number;
}

/** Result of FileProcessor.sanitize (#933). */
export interface SanitizeResult {
  readonly bytes: Uint8Array;
  readonly mediaType: string;
  readonly sha256: string;
  readonly metadata: MediaMetadata;
  /** True when the output is free of the requested metadata, even if the input was already clean. */
  readonly strippedMetadata: boolean;
}

/** Options for FileProcessor.inspect (#933). */
export interface InspectOptions {
  readonly blurhash?: boolean;
}

/** A file processor. */
export interface FileProcessor {
  /** The media types it reads, each a type or a family ("image/*"). */
  readonly mediaTypes: readonly string[];
  /** The file's text, or null for a file it does not read. */
  extractText(file: FileInput): Promise<ExtractedText | null>;
  /** The file's preview, or null for a file it does not preview. */
  preview(file: FileInput, options?: PreviewOptions): Promise<Preview | null>;
  /** Optional: verify magic bytes, cap pixel dimensions, and strip EXIF/metadata (#933). */
  sanitize?(file: FileInput, options?: SanitizeOptions): Promise<SanitizeResult | null>;
  /** Optional: extract dimensions, duration, and BlurHash without mutating bytes (#933). */
  inspect?(file: FileInput, options?: InspectOptions): Promise<MediaMetadata | null>;
}

/** Both inline and queued uploads require a processor to confirm the strip. */
export async function stripMetadata(
  readers: readonly FileProcessor[],
  file: FileInput,
  options: SanitizeOptions,
): Promise<SanitizeResult | null> {
  for (const reader of readers) {
    const result = await reader.sanitize?.(file, { ...options, stripExif: true });
    if (result?.strippedMetadata === true) return result;
  }
  return null;
}

/** Whether a processor that reads mediaTypes reads a file of mediaType. */
export function readsMediaType(mediaTypes: readonly string[], mediaType: string): boolean {
  const type = mediaType.split(';')[0]!.trim().toLowerCase();
  return mediaTypes.some(entry => {
    const want = entry.toLowerCase();
    return want === type || (want.endsWith('/*') && type.startsWith(want.slice(0, -1)));
  });
}
