import { randomUUID } from 'node:crypto';
import { createReadStream } from 'node:fs';
import { link, mkdir, open, readdir, readFile, rename, rm, rmdir, stat, writeFile } from 'node:fs/promises';
import { dirname, isAbsolute, join, sep } from 'node:path';
import { Readable } from 'node:stream';
import {
  DEFAULT_PAGE_SIZE,
  ObjectNotFoundError,
  checkObjectName,
  checkSignedUrlOptions,
  type Bucket,
  type BucketBody,
  type BucketObject,
  type BucketRead,
  type ListOptions,
  type ListPage,
  type PutOptions,
  type PutResult,
  type SignedUrlOptions,
} from './bucket.js';
import { CONTROL } from './bucket-http.js';

/*
A bucket on a directory of the host (#1088), which openBucket (./buckets)
opens for a connection whose provider is local, for a server, job or worker
on one host that keeps its objects without an emulator, as the Go runtime's
LocalBucket and the Rust runtime's bucket-local feature do, on the same
layout.

An object is the file at its name under the root, products/a.png at
<root>/products/a.png, and its content type, when a put gives one, a file of
the same name under <root>/.superschematic/types/. A put writes the bytes to
a file under <root>/.superschematic/tmp/ first, then moves it into place,
so a reader sees an object whole or not at all. A put with ifAbsent links
the written file at the name, which the file system does only when no file
has it (D142). A name is the path of a file: it has no empty, . or ..
segment, no leading or trailing slash and no backslash, it does not begin
with .superschematic/, and no object's name is a directory of another's. A
list walks the directory and sorts the names. It signs no URL: no HTTP
endpoint serves it.
*/

/** The directory under the root the bucket keeps its own files in. */
const RESERVED = '.superschematic';

/** Whether error says the file is not there: not found, or a file where a directory of the path should be. */
function isAbsent(error: unknown): boolean {
  const code = (error as { code?: unknown } | null)?.code;
  return code === 'ENOENT' || code === 'ENOTDIR';
}

/** The bucket named name whose objects are under root, an absolute path. Opening touches nothing; the first put makes the directories it needs. */
export function openLocalBucket(name: string, root: string): Bucket {
  if (!isAbsolute(root)) throw new Error(`bucket ${name}: a bucket's directory is ${root}; want an absolute path`);
  return new LocalBucket(name, root.replace(/[\\/]+$/u, '') || '/');
}

/** Compares names by their UTF-8 bytes, as the other providers order them. */
function byBytes(a: string, b: string): number {
  return Buffer.compare(Buffer.from(a), Buffer.from(b));
}

class LocalBucket implements Bucket {
  constructor(
    readonly name: string,
    private readonly root: string
  ) {}

  #path(name: string): string {
    checkObjectName(name);
    const reserved = name === RESERVED || name.startsWith(`${RESERVED}/`);
    const invalid =
      name.startsWith('/') || name.endsWith('/') || name.includes('\\') || name.split('/').some(segment => segment === '' || segment === '.' || segment === '..');
    if (invalid || reserved) {
      throw new Error(
        `object name ${JSON.stringify(name)} is no file's path under a bucket's directory: want slash-separated segments with no empty, . or .. segment and no backslash, outside ${RESERVED}/`
      );
    }
    return join(this.root, ...name.split('/'));
  }

  #typePath(name: string): string {
    return join(this.root, RESERVED, 'types', ...name.split('/'));
  }

  #tmpPath(): string {
    return join(this.root, RESERVED, 'tmp', randomUUID().replaceAll('-', ''));
  }

  #failure(operation: string, error: unknown): Error {
    return new Error(`bucket ${this.name}: ${operation}: ${error instanceof Error ? error.message : String(error)}`, { cause: error });
  }

  async #readType(name: string): Promise<string | undefined> {
    try {
      return await readFile(this.#typePath(name), 'utf8');
    } catch (error) {
      if (isAbsent(error)) return undefined;
      throw error;
    }
  }

  async #object(name: string, path: string): Promise<BucketObject | undefined> {
    let info;
    try {
      info = await stat(path);
    } catch (error) {
      if (isAbsent(error)) return undefined;
      throw error;
    }
    if (!info.isFile()) return undefined;
    const contentType = await this.#readType(name);
    return { name, size: info.size, ...(contentType !== undefined ? { contentType } : {}), updated: info.mtime };
  }

  /** Writes body to a new file under the bucket's own directory and returns its path and length. */
  async #writeTemporary(body: BucketBody): Promise<{ path: string; size: number }> {
    const path = this.#tmpPath();
    await mkdir(dirname(path), { recursive: true });
    const file = await open(path, 'wx');
    let size = 0;
    try {
      if (typeof body === 'string' || body instanceof Uint8Array) {
        const bytes = typeof body === 'string' ? new TextEncoder().encode(body) : body;
        await file.writeFile(bytes);
        size = bytes.byteLength;
      } else {
        const reader = body.getReader();
        try {
          for (;;) {
            const { done, value } = await reader.read();
            if (done) break;
            await file.write(value);
            size += value.byteLength;
          }
        } finally {
          reader.releaseLock();
        }
      }
      await file.sync();
    } catch (error) {
      await file.close();
      await rm(path, { force: true });
      throw error;
    }
    await file.close();
    return { path, size };
  }

  /** Records contentType as name's, or removes the one recorded. */
  async #writeType(name: string, contentType: string | undefined): Promise<void> {
    const path = this.#typePath(name);
    if (contentType === undefined || contentType === '') {
      await rm(path, { force: true });
      return;
    }
    await mkdir(dirname(path), { recursive: true });
    const tmp = this.#tmpPath();
    await writeFile(tmp, contentType);
    await rename(tmp, path);
  }

  /** Removes the directories path leaves empty, up to top. */
  async #prune(path: string, top: string): Promise<void> {
    for (let dir = dirname(path); dir !== top && dir.startsWith(top + sep); dir = dirname(dir)) {
      try {
        await rmdir(dir);
      } catch {
        return;
      }
    }
  }

  async put(name: string, body: BucketBody, options: PutOptions = {}): Promise<PutResult> {
    const path = this.#path(name);
    const contentType = options.contentType;
    if (contentType !== undefined && CONTROL.test(contentType)) throw new Error(`content type ${JSON.stringify(contentType)} holds a control character`);
    const operation = `put ${name}`;
    let written: { path: string; size: number };
    try {
      written = await this.#writeTemporary(body);
      await mkdir(dirname(path), { recursive: true });
    } catch (error) {
      throw this.#failure(operation, error);
    }
    if (options.ifAbsent) {
      // A link fails when a file has the name: the check and the write
      // are one step (D142).
      try {
        await link(written.path, path);
      } catch (error) {
        if ((error as { code?: unknown }).code !== 'EEXIST') throw this.#failure(operation, error);
        const held = await this.#object(name, path).catch(e => {
          throw this.#failure(operation, e);
        });
        if (held === undefined) throw this.#failure(operation, 'the object was there when put looked and gone when it read it; put it again');
        return { ...held, created: false };
      } finally {
        await rm(written.path, { force: true });
      }
    } else {
      try {
        await rename(written.path, path);
      } catch (error) {
        await rm(written.path, { force: true });
        throw this.#failure(operation, error);
      }
    }
    try {
      await this.#writeType(name, contentType);
      const info = await stat(path);
      return { name, size: written.size, ...(contentType ? { contentType } : {}), updated: info.mtime, created: true };
    } catch (error) {
      throw this.#failure(operation, error);
    }
  }

  async head(name: string): Promise<BucketObject | undefined> {
    const path = this.#path(name);
    try {
      return await this.#object(name, path);
    } catch (error) {
      throw this.#failure(`head ${name}`, error);
    }
  }

  async get(name: string): Promise<BucketRead> {
    const path = this.#path(name);
    let handle;
    try {
      handle = await open(path, 'r');
    } catch (error) {
      if (isAbsent(error)) throw new ObjectNotFoundError(this.name, name, { cause: error });
      throw this.#failure(`get ${name}`, error);
    }
    try {
      const info = await handle.stat();
      if (!info.isFile()) throw new ObjectNotFoundError(this.name, name);
      const contentType = await this.#readType(name);
      // The stream reads the file opened, and closes it at its end or when
      // the reader cancels.
      const stream = createReadStream(path, { fd: handle, autoClose: true });
      return {
        object: { name, size: info.size, ...(contentType !== undefined ? { contentType } : {}), updated: info.mtime },
        body: Readable.toWeb(stream) as unknown as ReadableStream<Uint8Array>,
      };
    } catch (error) {
      await handle.close();
      if (error instanceof ObjectNotFoundError) throw error;
      throw this.#failure(`get ${name}`, error);
    }
  }

  async delete(name: string): Promise<void> {
    const path = this.#path(name);
    try {
      const info = await stat(path);
      if (!info.isFile()) throw new ObjectNotFoundError(this.name, name);
      await rm(path);
    } catch (error) {
      if (error instanceof ObjectNotFoundError) throw error;
      if (isAbsent(error)) throw new ObjectNotFoundError(this.name, name, { cause: error });
      throw this.#failure(`delete ${name}`, error);
    }
    const typePath = this.#typePath(name);
    try {
      await rm(typePath);
      await this.#prune(typePath, join(this.root, RESERVED, 'types'));
    } catch {
      // No content type was recorded.
    }
    await this.#prune(path, this.root);
  }

  async #walk(dir: string, base: string, prefix: string, names: string[]): Promise<void> {
    let entries;
    try {
      entries = await readdir(dir, { withFileTypes: true });
    } catch (error) {
      if (isAbsent(error)) return;
      throw error;
    }
    for (const entry of entries) {
      if (base === '' && entry.name === RESERVED) continue;
      const name = base + entry.name;
      if (entry.isDirectory()) {
        const below = `${name}/`;
        // Only a directory whose names could begin with the prefix.
        if (below.startsWith(prefix) || prefix.startsWith(below)) await this.#walk(join(dir, entry.name), below, prefix, names);
      } else if (entry.isFile() && name.startsWith(prefix)) {
        names.push(name);
      }
    }
  }

  async list(options: ListOptions = {}): Promise<ListPage> {
    const pageSize = options.pageSize ?? DEFAULT_PAGE_SIZE;
    if (!Number.isInteger(pageSize) || pageSize <= 0) throw new Error(`a page holds ${pageSize} objects; want a whole number above 0`);
    const names: string[] = [];
    try {
      await this.#walk(this.root, '', options.prefix ?? '', names);
    } catch (error) {
      throw this.#failure('list', error);
    }
    names.sort(byBytes);
    const after = options.pageToken ?? '';
    const selected = names.filter(name => byBytes(name, after) > 0).slice(0, pageSize + 1);
    const more = selected.length > pageSize;
    if (more) selected.length = pageSize;
    const objects: BucketObject[] = [];
    for (const name of selected) {
      // A file removed since the walk is left out.
      const object = await this.#object(name, join(this.root, ...name.split('/'))).catch(error => {
        throw this.#failure('list', error);
      });
      if (object) objects.push(object);
    }
    return { objects, ...(more ? { nextPageToken: selected.at(-1)! } : {}) };
  }

  async signedUrl(name: string, options: SignedUrlOptions): Promise<string> {
    this.#path(name);
    checkSignedUrlOptions(options);
    throw new Error(
      `bucket ${this.name}: sign a ${options.method} URL for ${name}: a bucket on a local directory signs no URL, since no HTTP endpoint serves it; read and write its objects through the API`
    );
  }
}
