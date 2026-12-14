// Read-only and dynamic lazy IFileSystem wrappers for just-bash/browser.
// Rejects all mutating filesystem operations with EROFS while allowing
// on-demand materialization and per-session caching of parameterized virtual
// paths (for example `/events/YYYY-MM.jsonl` or `/orders/<id>.json`).
import { InMemoryFs, type FsStat, type IFileSystem, type InitialFiles } from 'just-bash/browser';

type ReadFileOpts = Parameters<IFileSystem['readFile']>[1];
type WriteFileOpts = Parameters<IFileSystem['writeFile']>[2];
type DirentList = Awaited<ReturnType<NonNullable<IFileSystem['readdirWithFileTypes']>>>;

export interface DynamicFileRule {
  /** Regex matched against normalized mount-relative paths (e.g. `/^\/events\/(\d{4}-\d{2})\.jsonl$/`). */
  readonly pattern: RegExp;
  /** Lazy content loader; return `null` when the path does not exist or is invalid. */
  readonly load: (match: RegExpMatchArray, normalizedPath: string) => Promise<string | null>;
}

function normalizePath(p: string): string {
  const parts = p.split('/').filter(seg => seg.length > 0 && seg !== '.');
  const out: string[] = [];
  for (const seg of parts) {
    if (seg === '..') out.pop();
    else out.push(seg);
  }
  return `/${out.join('/')}`;
}

function roError(op: string, path: string, reason: string): Error {
  return new Error(`EROFS: read-only file system, ${op} '${path}' (${reason})`);
}

/** Wraps any just-bash IFileSystem and rejects all mutating operations with EROFS. */
export class ReadOnlyFs implements IFileSystem {
  constructor(
    protected readonly inner: IFileSystem,
    protected readonly reason = 'virtual workspace files are read-only; use the api command for writes or /tmp for scratch files'
  ) {}

  readFile(path: string, options?: ReadFileOpts): Promise<string> {
    return this.inner.readFile(path, options);
  }
  readFileBuffer(path: string): Promise<Uint8Array> {
    return this.inner.readFileBuffer(path);
  }
  exists(path: string): Promise<boolean> {
    return this.inner.exists(path);
  }
  stat(path: string): Promise<FsStat> {
    return this.inner.stat(path);
  }
  lstat(path: string): Promise<FsStat> {
    return this.inner.lstat(path);
  }
  readdir(path: string): Promise<string[]> {
    return this.inner.readdir(path);
  }
  readdirWithFileTypes(path: string): Promise<DirentList> {
    if (this.inner.readdirWithFileTypes) return this.inner.readdirWithFileTypes(path);
    return this.inner.readdir(path).then(async names =>
      Promise.all(
        names.map(async name => {
          const st = await this.inner.stat(this.inner.resolvePath(path, name));
          return {
            name,
            isFile: st.isFile,
            isDirectory: st.isDirectory,
            isSymbolicLink: st.isSymbolicLink,
          };
        })
      )
    );
  }
  readlink(path: string): Promise<string> {
    return this.inner.readlink(path);
  }
  realpath(path: string): Promise<string> {
    return this.inner.realpath(path);
  }
  getAllPaths(): string[] {
    return this.inner.getAllPaths();
  }
  resolvePath(base: string, path: string): string {
    return this.inner.resolvePath(base, path);
  }

  async writeFile(path: string, _content: string | Uint8Array, _options?: WriteFileOpts): Promise<void> {
    throw roError('writeFile', path, this.reason);
  }
  async appendFile(path: string, _content: string | Uint8Array, _options?: WriteFileOpts): Promise<void> {
    throw roError('appendFile', path, this.reason);
  }
  async mkdir(path: string): Promise<void> {
    throw roError('mkdir', path, this.reason);
  }
  async rm(path: string): Promise<void> {
    throw roError('rm', path, this.reason);
  }
  async cp(_src: string, dest: string): Promise<void> {
    throw roError('cp', dest, this.reason);
  }
  async mv(_src: string, dest: string): Promise<void> {
    throw roError('mv', dest, this.reason);
  }
  async chmod(path: string): Promise<void> {
    throw roError('chmod', path, this.reason);
  }
  async symlink(_target: string, linkPath: string): Promise<void> {
    throw roError('symlink', linkPath, this.reason);
  }
  async link(_existingPath: string, newPath: string): Promise<void> {
    throw roError('link', newPath, this.reason);
  }
  async utimes(path: string): Promise<void> {
    throw roError('utimes', path, this.reason);
  }
}

/**
 * Read-only lazy InMemoryFs that also supports dynamic path patterns (such as
 * partitioned monthly JSONL files or parameterized record snapshots). Matching
 * paths are loaded once on first access, cached in memory for the lifetime of
 * the session, and served to every subsequent `readFile`, `stat`, or `ls` call.
 */
export class DynamicLazyFs extends ReadOnlyFs {
  private readonly mem: InMemoryFs;
  private readonly materialized = new Set<string>();
  private readonly inflight = new Map<string, Promise<boolean>>();

  constructor(
    initialFiles: InitialFiles,
    private readonly rules: readonly DynamicFileRule[] = [],
    reason?: string
  ) {
    const mem = new InMemoryFs(initialFiles);
    super(mem, reason);
    this.mem = mem;
  }

  private async ensureMaterialized(path: string): Promise<boolean> {
    const norm = normalizePath(path);
    if (this.materialized.has(norm) || (await this.mem.exists(norm))) {
      return true;
    }
    const existing = this.inflight.get(norm);
    if (existing) return existing;

    for (const rule of this.rules) {
      const match = rule.pattern.exec(norm);
      if (!match) continue;
      const promise = (async () => {
        try {
          const content = await rule.load(match, norm);
          if (content === null) return false;
          const parent = norm.slice(0, norm.lastIndexOf('/')) || '/';
          if (parent !== '/' && !(await this.mem.exists(parent))) {
            await this.mem.mkdir(parent, { recursive: true });
          }
          await this.mem.writeFile(norm, content);
          this.materialized.add(norm);
          return true;
        } finally {
          this.inflight.delete(norm);
        }
      })();
      this.inflight.set(norm, promise);
      return promise;
    }
    return false;
  }

  /** Clears a previously materialized dynamic path (or all materialized paths when omitted) so the next read re-loads fresh data. */
  async invalidate(path?: string): Promise<void> {
    if (path !== undefined) {
      const norm = normalizePath(path);
      this.materialized.delete(norm);
      if (await this.mem.exists(norm)) {
        await this.mem.rm(norm, { force: true }).catch(() => undefined);
      }
      return;
    }
    for (const norm of [...this.materialized]) {
      this.materialized.delete(norm);
      if (await this.mem.exists(norm)) {
        await this.mem.rm(norm, { force: true }).catch(() => undefined);
      }
    }
  }

  override async exists(path: string): Promise<boolean> {
    if (await this.mem.exists(path)) return true;
    return this.ensureMaterialized(path);
  }

  override async stat(path: string): Promise<FsStat> {
    if (!(await this.mem.exists(path))) {
      await this.ensureMaterialized(path);
    }
    return this.mem.stat(path);
  }

  override async lstat(path: string): Promise<FsStat> {
    if (!(await this.mem.exists(path))) {
      await this.ensureMaterialized(path);
    }
    return this.mem.lstat(path);
  }

  override async readFile(path: string, options?: ReadFileOpts): Promise<string> {
    if (!(await this.mem.exists(path))) {
      await this.ensureMaterialized(path);
    }
    return this.mem.readFile(path, options);
  }

  override async readFileBuffer(path: string): Promise<Uint8Array> {
    if (!(await this.mem.exists(path))) {
      await this.ensureMaterialized(path);
    }
    return this.mem.readFileBuffer(path);
  }

  override async realpath(path: string): Promise<string> {
    if (!(await this.mem.exists(path))) {
      await this.ensureMaterialized(path);
    }
    return this.mem.realpath(path);
  }
}
