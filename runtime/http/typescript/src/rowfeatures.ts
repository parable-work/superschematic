import { contentObjectName, ObjectNotFoundError, type Bucket, type ContentBucket } from './bucket.js';
import { isMember, type AccessCaller } from './caller.js';
import {
  DEFAULT_MAX_IMAGE_PIXELS,
  SNIFF_HEADER_BYTES,
  hasSvgActiveContent,
  isSniffedMediaTypeCompatible,
  readImageDimensions,
  sniffMediaType,
} from './media-sniff.js';
import { readsMediaType, stripMetadata, type FileProcessor } from './providers/files.js';
import { queueWakeKey, wakeAfterEnqueue } from './queue-wake.js';
import { sha256Stream } from './sha256.js';
import { MEMBERS_PRINCIPAL } from './share.js';
import { sqlitePlaceholders } from './sql-text.js';
import { NoTenantError, currentTenant, isSystemBypass, type TenantContext } from './tenancy.js';
import { uuidFromDb, uuidToDb, uuidValue } from './uuid.js';

/*
References and attachments on any row (D154), the ORM's references and
attachments members, which an ORM and a transaction hold when their
database declares @references or @attachments (or a table's Comments, whose
ref blocks are references too).

A reference is a row of a @references table's sub-table: the row that holds
it, the target's table and key, and a role. Every read keeps to what its
caller may read, through the target's and the holder's own repositories,
which apply the caller's audience and grants as any read of theirs does
(D156): a reference to a row the caller cannot read is left out entirely,
and referencedBy answers only the owner of a private row how many rows it
cannot see point at it. add and remove write the row that holds the
reference, so their caller needs what an update of that row needs. A
target's delete clears the references to it, a trigger's work, whatever
deletes it. The references of a row's documents
(#1348) are a trigger's too, under DOCUMENT_ROLE, which add, file and remove
leave to it.

An attachment is a row of an @attachments table's sub-table: a file in a
bucket, its name, media type, size, SHA-256, caption, uploader and time, and
the object that holds its bytes. A browser uploads it straight to the bucket
through a URL begin signs, so its bytes never pass through the API; complete
reads the object back, hashing it as it streams, and holds it to the size
and hash begin declared before the file joins the row. file copies or moves
a file onto another row, the same object, with no second upload. A change
of a file writes its row, so begin, complete, caption, detach and file need
what an update of that row needs, and file of the row it files onto too. A
file's delete enqueues its object's release, and release, which the released
queue's worker calls, deletes the object once no file of any table names
it. Extraction and previews are a file processor's (D159): complete asks
extraction, a file's first view asks its preview, and processed records
what the processor made.

On SQLite and D1 (D182) the members run the same reads and writes in
SQLite's words (sqlOf): a parameter ?n, a cast CAST(... AS TEXT), a ref
block matched through json_each, and no advisory lock, since a transaction
on SQLite holds the database's one write lock from its BEGIN IMMEDIATE, and
D1 runs each statement alone. A row's time reads back as its text there,
which the members read as a Date.
*/

/**
 * The role of the references a row's RichText documents hold (#1348): the
 * rows they link to, mention and hold in their blocks, which the database
 * keeps with each write of a document. An app adds and removes references
 * of any other role.
 */
export const DOCUMENT_ROLE = '@document';

/** A row of a table, by its type's name and its key in its wire form (a UUID in base62). */
export interface RowRef {
  readonly table: string;
  readonly key: string;
}

/** A sub-table of a row, as orm.ts describes it: the holder's repository member, the sub-table, its column of the row's key, and whether that key is a UUID. */
export interface RowTableDefinition {
  readonly member: string;
  readonly table: string;
  readonly row: string;
  readonly uuid?: boolean;
  /** Whether the sub-table is tenant-scoped (#923). */
  readonly tenantScoped?: boolean;
  /** Optional tenant column name; defaults to 'tenant_id'. */
  readonly tenantColumn?: string;
}

/** A @references table's sub-table, the tables it may point at (any when absent), and the most references a row holds. */
export interface ReferencesHolderDefinition extends RowTableDefinition {
  readonly tables?: readonly string[];
  readonly maxPerRow: number;
}

/** A table a reference may point at: its repository member, table and key column, whether its key is a UUID, and an @audience table's owner and resolved audience columns. */
export interface ReferenceTargetDefinition {
  readonly member: string;
  readonly table: string;
  readonly key: string;
  readonly uuid?: boolean;
  readonly owner?: string;
  readonly restricted?: string;
  /** Whether MEMBERS_PRINCIPAL among restricted's ids is everyone, and the table's rows may be public, a null restricted (#1360). */
  readonly members?: boolean;
  readonly public?: boolean;
  /** Whether the target table is tenant-scoped (#923). */
  readonly tenantScoped?: boolean;
  /** Optional tenant column name; defaults to 'tenant_id'. */
  readonly tenantColumn?: string;
}

/** A table's Comments messages sub-table, whose ref blocks are the row's references too: its blocks, state and message id columns. */
export interface CommentsSourceDefinition extends RowTableDefinition {
  readonly blocks: string;
  readonly state: string;
  readonly id: string;
}

/** The references of a database, by holder type, target type and conversation (D154). */
export interface RowReferencesDefinition {
  readonly holders: Readonly<Record<string, ReferencesHolderDefinition>>;
  readonly targets: Readonly<Record<string, ReferenceTargetDefinition>>;
  readonly comments?: Readonly<Record<string, CommentsSourceDefinition>>;
}

/** Sanitization policy on an @attachments holder (#933). */
export interface AttachmentsSanitizeDefinition {
  readonly stripExif?: boolean;
  readonly canonicalizeMp4?: boolean;
  readonly rejectSvgScripts?: boolean;
  readonly maxImagePixels?: number;
}

/** One declarative resized thumbnail variant on an @attachments holder (#933). */
export interface AttachmentThumbnailDefinition {
  readonly name: string;
  readonly maxWidth: number;
  readonly maxHeight: number;
  readonly format: 'webp' | 'jpeg' | 'png';
}

/** Declarative derivatives policy on an @attachments holder (#933). */
export interface AttachmentsDerivativesDefinition {
  /** Quoted SQL table name of derivatives.queue, when async processing is configured. */
  readonly queue?: string;
  /** Logical queue name for wakeAfterEnqueue. */
  readonly queueName?: string;
  readonly blurhash?: boolean;
  readonly thumbnails?: readonly AttachmentThumbnailDefinition[];
}

/** An @attachments table's sub-table, its bounds, media policy (#933), and the released queue's table. */
export interface AttachmentsHolderDefinition extends RowTableDefinition {
  readonly maxFileBytes: number;
  readonly maxRowBytes: number;
  readonly maxFiles: number;
  readonly mediaTypes?: readonly string[];
  readonly released: string;
  /** The holder table's @searchable indexing queue when attachments are indexed (D155). */
  readonly searchQueue?: string;
  /** True when the sub-table carries the #933 media columns (sniffed_media_type, width, height, blurhash, sanitized, derivatives). */
  readonly mediaColumns?: boolean;
  /** True when completeUpload verifies magic bytes against declared mediaType and mediaTypes (#933). */
  readonly verifyMagicBytes?: boolean;
  readonly sanitize?: AttachmentsSanitizeDefinition;
  readonly derivatives?: AttachmentsDerivativesDefinition;
}

/** The attachments of a database, by holder type (D154). */
export interface AttachmentsDefinition {
  readonly holders: Readonly<Record<string, AttachmentsHolderDefinition>>;
}

/** A reference a row holds. */
export interface Reference {
  readonly id: string;
  readonly from: RowRef;
  readonly to: RowRef;
  /** Its role, "" for none. */
  readonly role: string;
  readonly addedBy?: string;
  readonly addedAt: Date;
}

/** A row that points at another: through a reference it holds, with its role, or through a ref block of a message of its conversation. */
export interface Backlink extends RowRef {
  readonly via: 'reference' | 'comment';
  readonly role?: string;
  /** The message, for a ref block. */
  readonly message?: number;
}

/** The rows that point at a row, as its reader may see them. */
export interface Backlinks {
  readonly items: readonly Backlink[];
  /**
   * How many rows the reader cannot see point at the row: present only for
   * the owner of a row whose audience is not everyone (D156). Anyone else
   * hears of the rows they see, and of no others.
   */
  readonly hidden?: number;
}

/** One generated derivative variant stored alongside an attachment (#933). */
export interface AttachmentDerivative {
  readonly key: string;
  readonly width: number;
  readonly height: number;
  readonly mediaType: string;
  readonly size: number;
}

/** Where an attachment stands in its lifecycle (D154, #933). */
export type AttachmentState = 'pending' | 'processing' | 'ready' | 'failed';

/** A file of a row. */
export interface Attachment {
  readonly id: string;
  /** The row that holds it. */
  readonly table: string;
  readonly key: string;
  readonly name: string;
  readonly mediaType: string;
  readonly size: number;
  /** The SHA-256 of its bytes, 64 lowercase hex digits. */
  readonly contentHash: string;
  /** The bucket's object that holds its bytes, which a file filed elsewhere shares. */
  readonly objectKey: string;
  readonly caption?: string;
  /** pending while upload is under way, processing during media sanitization/derivatives, ready once downloadable, or failed. */
  readonly state: AttachmentState;
  readonly uploadedBy?: string;
  readonly uploadedAt: Date;
  readonly expiresAt?: Date;
  /** The file it was filed from, as table:key:id. */
  readonly filedFrom?: string;
  readonly extraction: ProcessingState;
  readonly extractedText?: string;
  readonly preview: ProcessingState;
  readonly previewObject?: string;
  readonly sniffedMediaType?: string;
  readonly width?: number;
  readonly height?: number;
  readonly blurhash?: string;
  readonly sanitized?: boolean;
  readonly derivatives?: Readonly<Record<string, AttachmentDerivative>>;
}

/** A file processor's state of an attachment's text or preview (D159): none asked, asked, made, or failed. */
export type ProcessingState = 'none' | 'pending' | 'done' | 'failed';

/** What a browser sends its upload with: a PUT of the file's bytes to url, with headers, before expiresAt. */
export interface Upload {
  readonly url: string;
  readonly method: 'PUT';
  readonly headers: Readonly<Record<string, string>>;
  readonly expiresAt: Date;
}

/** A Comments attachment block that names a file of the row's Attachments by its id. */
export interface AttachmentBlock {
  readonly kind: 'attachment';
  readonly uri: string;
  readonly name: string;
  readonly mediaType: string;
  readonly bytes: number;
  readonly sha256: string;
}

/** The reference operations of an ORM whose database declares @references or Comments (orm.references). */
export interface References {
  /** Makes from point at to with role ("" unless given), once per target and role; answers the reference, the one there when it was there. */
  add(input: { readonly from: RowRef; readonly to: RowRef; readonly role?: string }): Promise<Reference>;
  /** Stops from pointing at to with role, or with any role but DOCUMENT_ROLE when role is absent; answers how many it removed. */
  remove(input: { readonly from: RowRef; readonly to: RowRef; readonly role?: string }): Promise<number>;
  /** The references row holds, oldest first, each to a row the reader can read. */
  of(row: RowRef): Promise<Reference[]>;
  /** The rows that point at row, across every table, each one the reader can read, most recent first. */
  referencedBy(row: RowRef, options?: { readonly limit?: number }): Promise<Backlinks>;
}

/** A bucket an attachment's upload, download or release reads: a plain bucket, or a content-addressed one (D142) whose objects are sha256/<hex>. */
export type AttachmentsBucket = Bucket | ContentBucket;

/** Options for attachments.complete (#933). */
export interface CompleteUploadOptions {
  readonly bucket: AttachmentsBucket;
  /** Optional FileProcessor (or list of processors) for inline sanitization and derivative generation. */
  readonly processor?: FileProcessor;
  readonly processors?: readonly FileProcessor[];
  /** Maximum byte size eligible for synchronous inline sanitization; 10 MiB unless set. */
  readonly inlineSanitizeMaxBytes?: number;
}

/** Input for attachments.finishProcessing (#933): transitions a processing attachment to ready or failed. */
export interface FinishProcessingInput {
  readonly table: string;
  readonly id: string;
  readonly state: 'ready' | 'failed';
  readonly objectKey?: string;
  readonly mediaType?: string;
  readonly size?: number;
  readonly contentHash?: string;
  readonly sniffedMediaType?: string;
  readonly width?: number;
  readonly height?: number;
  readonly blurhash?: string;
  readonly sanitized?: boolean;
  readonly derivatives?: Readonly<Record<string, AttachmentDerivative>>;
}

/** The attachment operations of an ORM whose database declares @attachments (orm.attachments). */
export interface Attachments {
  /** Whether table is an @attachments table, whose rows hold files; no other is asked for a file. */
  holds(table: string): boolean;
  /** Returns the holder policy for table, if declared (#933). */
  holder?(table: string): AttachmentsHolderDefinition | undefined;
  /**
   * Starts an upload of a file to row: a pending file, held to the
   * declaration's bounds with the row's other files and uploads, and a URL
   * the browser PUTs the bytes to, which expires after expiresInSeconds
   * (an hour unless set). Over a ContentBucket (D142), objects are named
   * sha256/<hex>; when the bucket already holds those bytes (matching size
   * on head), the file is marked ready directly and upload is omitted.
   */
  begin(
    input: { readonly to: RowRef; readonly name: string; readonly mediaType: string; readonly size: number; readonly sha256: string; readonly caption?: string },
    options: { readonly bucket: Bucket; readonly expiresInSeconds?: number }
  ): Promise<{ readonly attachment: Attachment; readonly upload: Upload }>;
  begin(
    input: { readonly to: RowRef; readonly name: string; readonly mediaType: string; readonly size: number; readonly sha256: string; readonly caption?: string },
    options: { readonly bucket: ContentBucket; readonly expiresInSeconds?: number }
  ): Promise<{ readonly attachment: Attachment; readonly upload?: Upload }>;
  begin(
    input: { readonly to: RowRef; readonly name: string; readonly mediaType: string; readonly size: number; readonly sha256: string; readonly caption?: string },
    options: { readonly bucket: AttachmentsBucket; readonly expiresInSeconds?: number }
  ): Promise<{ readonly attachment: Attachment; readonly upload?: Upload }>;
  /** Checks an upload's bytes against size, SHA-256, magic bytes, and pixel caps, sanitizes inline or stages for async processing (#933). */
  complete(file: FileRef, options: CompleteUploadOptions): Promise<Attachment>;
  /** Transitions a processing attachment to ready or failed after async sanitization/derivative generation (#933). */
  finishProcessing?(input: FinishProcessingInput): Promise<Attachment>;
  /** Count live references across holders before discarding a worker's source object. */
  objectRefs?(objectKey: string): Promise<number>;
  /** The ready files of row, oldest first. */
  list(row: RowRef): Promise<Attachment[]>;
  /** One file of a table's row. */
  get(file: FileRef): Promise<Attachment>;
  /** A URL that downloads the file's bytes (or a named derivative variant) until it expires (an hour unless set), and the file. */
  download(
    file: FileRef,
    options: { readonly bucket: AttachmentsBucket; readonly expiresInSeconds?: number; readonly variant?: string }
  ): Promise<{ readonly url: string; readonly expiresAt: Date; readonly attachment: Attachment; readonly variant?: string }>;
  /** Sets the file's caption, or clears it with null. */
  caption(file: FileRef & { readonly caption: string | null }): Promise<Attachment>;
  /** Removes the file from its row; its object is released once no file names it. */
  detach(file: FileRef): Promise<void>;
  /**
   * Files the file onto another row, which may be of another table, with no
   * second upload: a copy that names the same object, or with move the file
   * itself, leaving its row. When the file's table keeps references that may
   * point at to's table, its row then points at to, with role (filed unless
   * given), so to lists it in its backlinks.
   */
  file(input: FileRef & { readonly to: RowRef; readonly move?: boolean; readonly role?: string }): Promise<Attachment>;
  /** A released message's work, which the released queue's worker calls: deletes the object, its preview, and its derivatives once no file names it. */
  release(message: { readonly objectKey: string; readonly derivativeKeys?: readonly string[] }, options: { readonly bucket: AttachmentsBucket }): Promise<{ readonly deleted: boolean }>;
  /**
   * The objects whose extraction or preview a processor has yet to make, each
   * once, oldest first. Under the system bypass with no tenant active, a
   * tenant-scoped table's files of every tenant are read, each object once per
   * tenant, with tenantId naming the tenant (#1080).
   */
  pending(kind: 'extraction' | 'preview', options?: { readonly limit?: number }): Promise<PendingFile[]>;
  /** Records what a file processor made of an object, on every file of the active tenant that names it; answers how many. */
  processed(input: {
    readonly objectKey: string;
    readonly extraction?: { readonly state: 'done' | 'failed'; readonly text?: string };
    readonly preview?: { readonly state: 'done' | 'failed'; readonly object?: string };
  }): Promise<number>;
}

/** An object whose extraction or preview a processor has yet to make. */
export interface PendingFile {
  readonly objectKey: string;
  readonly mediaType: string;
  readonly contentHash: string;
  /** The tenant whose files name the object, when pending read every tenant's under the system bypass (#1080). */
  readonly tenantId?: string;
}

/** A file, by the table of its row and its id. */
export interface FileRef {
  readonly table: string;
  readonly id: string;
}

/** The ORM's references member, on a database that declares them. */
export interface ReferencesMembers {
  readonly references: References;
}

/** The ORM's attachments member, on a database that declares them. */
export interface AttachmentsMembers {
  readonly attachments: Attachments;
}

/**
 * A references or attachments operation the declaration's rules refuse:
 * code names which, details what.
 */
export class RowFeatureError extends Error {
  constructor(
    readonly code:
      | 'not_a_holder'
      | 'not_a_target'
      | 'table_not_allowed'
      | 'too_many'
      | 'invalid'
      | 'media_type'
      | 'too_large'
      | 'row_full'
      | 'not_pending'
      | 'expired'
      | 'not_uploaded'
      | 'mismatch'
      | 'media_type_mismatch'
      | 'image_too_large'
      | 'sanitize_failed'
      | 'attachment_processing'
      | 'not_ready',
    message: string,
    readonly details: Readonly<Record<string, unknown>> = {}
  ) {
    super(message);
    this.name = 'RowFeatureError';
  }
}

/** The Comments attachment block of a ready file: its uri attachment:<id>. */
export function attachmentBlock(file: Attachment): AttachmentBlock {
  return { kind: 'attachment', uri: `attachment:${file.id}`, name: file.name, mediaType: file.mediaType, bytes: file.size, sha256: file.contentHash };
}

/** The name of the object that holds an object's preview, which a file processor writes and a release deletes with it. */
export function previewObjectOf(objectKey: string): string {
  return `previews/${objectKey}`;
}

/** The deterministic bucket key for a declarative derivative variant (#933), deleted by release when unreferenced. */
export function derivativeObjectOf(objectKey: string, name: string, format: string): string {
  return `derivatives/${objectKey}/${name}.${format}`;
}

/** A repository's read of rows by key, as the references read targets and holders through. */
interface KeyReader {
  getManyByIds(ids: readonly unknown[]): Promise<Map<unknown, unknown>>;
}

/** What the members run through: the ORM or the transaction that holds them. */
export interface RowFeatureHost {
  /** The dialect of the database the host's statements run on (D182); Postgres unless sqlite. */
  readonly dialect?: 'postgres' | 'sqlite';
  /** The DB service name, for keying QUEUE_WAKES by "<database>/<queue>" (D145). */
  readonly database?: string;
  readonly references?: RowReferencesDefinition;
  readonly attachments?: AttachmentsDefinition;
  /** Runs a statement as written, reading every row. */
  query(text: string, values: readonly unknown[]): Promise<{ rows: Record<string, unknown>[]; rowCount: number }>;
  /** The repository of a table, by its member, which reads as the ORM's reader. */
  repository(member: string): KeyReader | undefined;
  /**
   * Throws the repository's refusal of a write of the row of member whose
   * key, in its wire form, is key, a row the ORM's reader sees, when it may
   * not write it: the refusal of an update of the row.
   */
  requireWrite(member: string, key: string): Promise<void>;
  /** Runs fn in a transaction, the host's own, or a savepoint of it. */
  transaction<T>(fn: (host: RowFeatureHost) => Promise<T>): Promise<T>;
  /** The user the writes record. */
  actingUser(): string | undefined;
  /** Whom the reads keep to: every row, or a caller. */
  sees(): 'all' | AccessCaller;
  /** Active tenant scope and system-bypass state (#923). */
  tenantScope?(): { readonly tenant: TenantContext | undefined; readonly bypass: boolean };
  notFound(message: string): Error;
}

const DEFAULT_LIMIT = 100;
const MAX_LIMIT = 1000;
/** The most holders referencedBy reads of a row before it reads which the reader sees. */
const MAX_SCAN = 10_000;
/** The most keys one read of a repository asks for. */
const BATCH = 500;
/** How long an upload's URL lives unless begin is told, and the longest it may. */
const DEFAULT_UPLOAD_SECONDS = 60 * 60;
const MAX_UPLOAD_SECONDS = 7 * 24 * 60 * 60;
/** How long after an upload's URL expires its never-completed file is released. */
const RELEASE_GRACE_SECONDS = 60 * 60;
const SHA256_HEX = /^[0-9a-f]{64}$/u;
/** A media type a file may have (D154): a lowercase type/subtype without parameters. */
export const MEDIA_TYPE = /^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}\/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$/u;

/** The ORM's references and attachments members over host, as the database declares them. */
export function rowFeatureMembers(host: RowFeatureHost): Partial<ReferencesMembers & AttachmentsMembers> {
  const out: Partial<ReferencesMembers & AttachmentsMembers> = {};
  const dialect = inDialect(host);
  if (host.references) Object.assign(out, { references: referencesOf(dialect) });
  if (host.attachments) Object.assign(out, { attachments: attachmentsOf(dialect) });
  return out;
}

// ---- the dialect ----

/** The words of a statement that differ between Postgres and SQLite (D182). */
interface Sql {
  /** text with each $n a parameter of the dialect. */
  readonly statement: (text: string) => string;
  /** expr as text, as a key or an id compares. */
  readonly text: (expr: string) => string;
  /** expr as an integer, as a count reads. */
  readonly int: (expr: string) => string;
  /** The database's clock. */
  readonly now: string;
  /** A share lock of the row a statement reads, or none. */
  readonly forShare: string;
  /** Whether a statement may take an advisory lock. */
  readonly locks: boolean;
}

const POSTGRES_SQL: Sql = {
  statement: text => text,
  text: expr => `${expr}::text`,
  int: expr => `${expr}::int`,
  now: 'now()',
  forShare: ' FOR SHARE',
  locks: true,
};

/** SQLite's, which holds a time as its RFC 3339 text to the millisecond, as its schema's defaults write it. */
const SQLITE_SQL: Sql = {
  statement: sqlitePlaceholders,
  text: expr => `CAST(${expr} AS TEXT)`,
  int: expr => `CAST(${expr} AS INTEGER)`,
  now: "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')",
  forShare: '',
  locks: false,
};

function sqlOf(host: RowFeatureHost): Sql {
  return host.dialect === 'sqlite' ? SQLITE_SQL : POSTGRES_SQL;
}

/** A time a row read holds: a Date on Postgres, its text on SQLite. */
function timeOf(value: unknown): Date {
  return value instanceof Date ? value : new Date(String(value));
}

/** A boolean a row read holds: true on Postgres, 1 on SQLite. */
function truthOf(value: unknown): boolean {
  return value === true || value === 1 || value === 1n;
}

/** host's statements written in its dialect's words, $n among them. */
function inDialect(host: RowFeatureHost): RowFeatureHost {
  const sql = sqlOf(host);
  if (sql === POSTGRES_SQL) return host;
  return {
    ...host,
    query: (text, values) => host.query(sql.statement(text), values),
    transaction: fn => host.transaction(h => fn(inDialect(h))),
  };
}

// ---- keys ----

function dbKey(uuid: boolean | undefined, key: string): string {
  if (typeof key !== 'string' || key === '') throw new RowFeatureError('invalid', `a row's key is a non-empty string, not ${JSON.stringify(key)}`);
  return uuid ? uuidToDb(key) : key;
}

function wireKey(uuid: boolean | undefined, text: string): string {
  return uuid ? uuidFromDb(text) : text;
}

function sameSubject(a: string | undefined, b: string | undefined): boolean {
  if (a === undefined || b === undefined) return false;
  const x = uuidValue(a);
  const y = uuidValue(b);
  return x !== undefined ? x === y : a === b;
}

/** The keys of keys the reader of member sees, in their wire form. */
async function visibleKeys(host: RowFeatureHost, member: string, keys: readonly string[]): Promise<Set<string>> {
  const repository = host.repository(member);
  if (!repository) throw new Error(`orm: no repository ${member}`);
  const seen = new Set<string>();
  for (let i = 0; i < keys.length; i += BATCH) {
    const rows = await repository.getManyByIds(keys.slice(i, i + BATCH));
    for (const key of rows.keys()) seen.add(String(key));
  }
  return seen;
}

/** Throws not found unless the reader sees the row of member. */
async function mustSee(host: RowFeatureHost, row: RowRef, member: string): Promise<void> {
  if (!(await visibleKeys(host, member, [row.key])).has(row.key)) throw host.notFound(`${row.table} ${row.key} is not there`);
}

/**
 * Throws not found unless the reader sees the row of member, and the
 * refusal of an update of it unless it may write it: a row's references and
 * its files are the row's own, so a change of them is a write of the row.
 */
async function mustWrite(host: RowFeatureHost, row: RowRef, member: string): Promise<void> {
  await mustSee(host, row, member);
  await host.requireWrite(member, row.key);
}

/**
 * Holds name's advisory lock to the end of the transaction on Postgres. On
 * SQLite the transaction holds the database's write lock, and D1 runs each
 * statement alone, so there is none to take.
 */
async function lock(host: RowFeatureHost, name: string): Promise<void> {
  if (!sqlOf(host).locks) return;
  await host.query('SELECT pg_advisory_xact_lock(hashtextextended($1, 0))', [name]);
}

function limitOf(limit: number | undefined): number {
  if (limit === undefined) return DEFAULT_LIMIT;
  if (!Number.isInteger(limit) || limit < 1 || limit > MAX_LIMIT) throw new RowFeatureError('invalid', `a limit is a whole number from 1 to ${MAX_LIMIT}, not ${limit}`);
  return limit;
}

function tenantColQuoted(def: { readonly tenantColumn?: string }): string {
  const raw = def.tenantColumn ?? 'tenant_id';
  const unquoted = raw.startsWith('"') && raw.endsWith('"') && raw.length > 1 ? raw.slice(1, -1).replaceAll('""', '"') : raw;
  return `"${unquoted.replaceAll('"', '""')}"`;
}

function hostTenantScope(host: RowFeatureHost): { readonly tenant: TenantContext | undefined; readonly bypass: boolean } {
  return host.tenantScope ? host.tenantScope() : { tenant: currentTenant(), bypass: isSystemBypass() };
}

function tenantForRead(host: RowFeatureHost, def: { readonly table: string; readonly tenantScoped?: boolean }): TenantContext | undefined {
  if (!def.tenantScoped) return undefined;
  const { tenant, bypass } = hostTenantScope(host);
  if (tenant) return tenant;
  if (bypass) return undefined;
  throw new NoTenantError(`row features: ${def.table} is tenant-scoped and requires an active TenantContext or system bypass`);
}

function tenantForWrite(host: RowFeatureHost, def: { readonly table: string; readonly tenantScoped?: boolean }): TenantContext | undefined {
  if (!def.tenantScoped) return undefined;
  const { tenant } = hostTenantScope(host);
  if (tenant) return tenant;
  throw new NoTenantError(`row features: writing to tenant-scoped table ${def.table} requires an active TenantContext`);
}

// ---- references ----

/** Refuses the role of the references the database keeps itself (#1348). */
function appRole(role: string | undefined): void {
  if (role === DOCUMENT_ROLE) {
    throw new RowFeatureError('invalid', `the role ${DOCUMENT_ROLE} is of the references a row's documents hold, which change with the document`);
  }
}

function referencesOf(host: RowFeatureHost): References {
  const definition = host.references!;
  const sql = sqlOf(host);
  const holderOf = (table: string): ReferencesHolderDefinition => {
    const holder = definition.holders[table];
    if (!holder) throw new RowFeatureError('not_a_holder', `${table} keeps no references: it is no @references table`, { table });
    return holder;
  };
  const targetOf = (table: string): ReferenceTargetDefinition => {
    const target = definition.targets[table];
    if (!target) throw new RowFeatureError('not_a_target', `${table} is no table a reference may point at`, { table });
    return target;
  };
  const reference = (from: RowRef, holder: ReferencesHolderDefinition, row: Record<string, unknown>): Reference => {
    const to = definition.targets[String(row.target_table)];
    return {
      id: uuidFromDb(row.id),
      from,
      to: { table: String(row.target_table), key: wireKey(to?.uuid, String(row.target_key)) },
      role: String(row.role ?? ''),
      ...(row.added_by ? { addedBy: uuidFromDb(row.added_by) } : {}),
      addedAt: timeOf(row.added_at),
    };
  };
  const columns = (_holder: ReferencesHolderDefinition) => `${sql.text('id')} AS id, "target_table", "target_key", "role", ${sql.text('added_by')} AS added_by, "added_at"`;

  return {
    async add({ from, to, role = '' }) {
      const holder = holderOf(from.table);
      const target = targetOf(to.table);
      if (holder.tables && !holder.tables.includes(to.table)) {
        throw new RowFeatureError('table_not_allowed', `${from.table} points only at ${holder.tables.join(', ')}, and not at ${to.table}`, { table: to.table, allowed: holder.tables });
      }
      if (typeof role !== 'string' || role.length > 128) throw new RowFeatureError('invalid', 'a reference\'s role is a string of at most 128 characters');
      appRole(role);
      const fromKey = dbKey(holder.uuid, from.key);
      const toKey = dbKey(target.uuid, to.key);
      const holderTenant = tenantForWrite(host, holder);
      const targetTenant = tenantForRead(host, target);
      return host.transaction(async h => {
        // A reader who sees neither row is told the same of each: it is not
        // there, so a reference never shows whether a hidden row exists.
        await mustWrite(h, from, holder.member);
        await mustSee(h, to, target.member);
        await lock(h, `references:${holder.table}:${fromKey}`);
        const targetArgs: unknown[] = [toKey];
        let targetWhere = `${target.key} = $1`;
        if (targetTenant) {
          targetArgs.push(targetTenant.tenantId);
          targetWhere += ` AND ${tenantColQuoted(target)} = $${targetArgs.length}`;
        }
        const keyText = (await h.query(`SELECT ${sql.text(target.key)} AS key FROM ${target.table} WHERE ${targetWhere}`, targetArgs)).rows[0]?.key;
        if (keyText === undefined) throw h.notFound(`${to.table} ${to.key} is not there`);
        const heldArgs: unknown[] = [fromKey, to.table, keyText, role];
        let heldWhere = `${holder.row} = $1 AND "target_table" = $2 AND "target_key" = $3 AND "role" = $4`;
        if (holderTenant) {
          heldArgs.push(holderTenant.tenantId);
          heldWhere += ` AND ${tenantColQuoted(holder)} = $${heldArgs.length}`;
        }
        const held = await h.query(`SELECT ${columns(holder)} FROM ${holder.table} WHERE ${heldWhere}`, heldArgs);
        if (held.rows[0]) return reference(from, holder, held.rows[0]);
        const countArgs: unknown[] = [fromKey];
        let countWhere = `${holder.row} = $1 AND "role" <> '${DOCUMENT_ROLE}'`;
        if (holderTenant) {
          countArgs.push(holderTenant.tenantId);
          countWhere += ` AND ${tenantColQuoted(holder)} = $${countArgs.length}`;
        }
        const count = Number((await h.query(`SELECT ${sql.int('count(*)')} AS n FROM ${holder.table} WHERE ${countWhere}`, countArgs)).rows[0]?.n ?? 0);
        if (count >= holder.maxPerRow) {
          throw new RowFeatureError('too_many', `${from.table} ${from.key} holds ${count} references, the most it may`, { max: holder.maxPerRow });
        }
        const user = h.actingUser();
        const insertCols = [holder.row, '"target_table"', '"target_key"', '"role"', '"added_by"'];
        const insertVals: unknown[] = [fromKey, to.table, keyText, role, user === undefined ? null : uuidToDb(user)];
        if (holderTenant) {
          insertCols.push(tenantColQuoted(holder));
          insertVals.push(holderTenant.tenantId);
        }
        const placeholders = insertVals.map((_, i) => `$${i + 1}`).join(', ');
        const inserted = await h.query(
          `INSERT INTO ${holder.table} (${insertCols.join(', ')}) VALUES (${placeholders}) RETURNING ${columns(holder)}`,
          insertVals
        );
        return reference(from, holder, inserted.rows[0]!);
      });
    },

    async remove({ from, to, role }) {
      appRole(role);
      const holder = holderOf(from.table);
      const target = targetOf(to.table);
      const fromKey = dbKey(holder.uuid, from.key);
      const toKey = dbKey(target.uuid, to.key);
      const holderTenant = tenantForRead(host, holder);
      return host.transaction(async h => {
        await mustWrite(h, from, holder.member);
        const values: unknown[] = [fromKey, to.table, toKey];
        let extraWhere = '';
        if (role !== undefined) {
          values.push(role);
          extraWhere += ` AND "role" = $${values.length}`;
        } else {
          extraWhere += ` AND "role" <> '${DOCUMENT_ROLE}'`;
        }
        if (holderTenant) {
          values.push(holderTenant.tenantId);
          extraWhere += ` AND ${tenantColQuoted(holder)} = $${values.length}`;
        }
        const removed = await h.query(`DELETE FROM ${holder.table} WHERE ${holder.row} = $1 AND "target_table" = $2 AND "target_key" = ${sql.text('$3')}${extraWhere}`, values);
        return removed.rowCount;
      });
    },

    async of(row) {
      const holder = holderOf(row.table);
      const fromKey = dbKey(holder.uuid, row.key);
      const holderTenant = tenantForRead(host, holder);
      await mustSee(host, row, holder.member);
      const values: unknown[] = [fromKey];
      let where = `${holder.row} = $1`;
      if (holderTenant) {
        values.push(holderTenant.tenantId);
        where += ` AND ${tenantColQuoted(holder)} = $${values.length}`;
      }
      const rows = (await host.query(`SELECT ${columns(holder)} FROM ${holder.table} WHERE ${where} ORDER BY "added_at", id`, values)).rows;
      const references = rows.map(r => reference(row, holder, r));
      // Each target the reader cannot read is left out, so its existence
      // does not show.
      const byTable = new Map<string, string[]>();
      for (const r of references) byTable.set(r.to.table, [...(byTable.get(r.to.table) ?? []), r.to.key]);
      const seen = new Map<string, Set<string>>();
      for (const [table, keys] of byTable) {
        const target = definition.targets[table];
        seen.set(table, target ? await visibleKeys(host, target.member, keys) : new Set());
      }
      return references.filter(r => seen.get(r.to.table)?.has(r.to.key));
    },

    async referencedBy(row, options = {}) {
      const limit = limitOf(options.limit);
      const target = targetOf(row.table);
      const key = dbKey(target.uuid, row.key);
      const targetTenant = tenantForRead(host, target);
      await mustSee(host, row, target.member);
      const targetArgs: unknown[] = [key];
      let targetWhere = `${target.key} = $1`;
      if (targetTenant) {
        targetArgs.push(targetTenant.tenantId);
        targetWhere += ` AND ${tenantColQuoted(target)} = $${targetArgs.length}`;
      }
      const keyText = (await host.query(`SELECT ${sql.text(target.key)} AS key FROM ${target.table} WHERE ${targetWhere}`, targetArgs)).rows[0]?.key;
      if (keyText === undefined) throw host.notFound(`${row.table} ${row.key} is not there`);
      // Every row that points at the row, as the system reads them: the
      // references held to it, then the ref blocks of messages that name it.
      interface Found {
        readonly table: string;
        readonly key: string;
        readonly via: 'reference' | 'comment';
        readonly role?: string;
        readonly message?: number;
        readonly at: number;
      }
      const found: Found[] = [];
      for (const [table, holder] of Object.entries(definition.holders)) {
        if (holder.tables && !holder.tables.includes(row.table)) continue;
        const holderTenant = tenantForRead(host, holder);
        const refArgs: unknown[] = [row.table, keyText];
        let refWhere = `"target_table" = $1 AND "target_key" = $2`;
        if (holderTenant) {
          refArgs.push(holderTenant.tenantId);
          refWhere += ` AND ${tenantColQuoted(holder)} = $${refArgs.length}`;
        }
        const rows = (
          await host.query(
            `SELECT ${sql.text(holder.row)} AS holder, "role", "added_at" FROM ${holder.table} WHERE ${refWhere} ORDER BY "added_at" DESC LIMIT ${MAX_SCAN}`,
            refArgs
          )
        ).rows;
        for (const r of rows) found.push({ table, key: wireKey(holder.uuid, String(r.holder)), via: 'reference', role: String(r.role ?? ''), at: timeOf(r.added_at).getTime() });
      }
      const ids = target.uuid ? [uuidFromDb(keyText), keyText] : [keyText];
      for (const [table, source] of Object.entries(definition.comments ?? {})) {
        const sourceTenant = tenantForRead(host, source);
        // A ref block of a message that names the row: JSONB containment on
        // Postgres, and on SQLite, whose blocks are JSON text, a block
        // json_each finds.
        const probes: unknown[] = host.dialect === 'sqlite' ? [row.table, ...ids] : ids.map(id => JSON.stringify([{ kind: 'ref', schema: row.table, id }]));
        const conditions =
          host.dialect === 'sqlite'
            ? `EXISTS (SELECT 1 FROM json_each(${source.blocks}) AS block WHERE json_extract(block.value, '$.kind') = 'ref' AND json_extract(block.value, '$.schema') = $1 AND json_extract(block.value, '$.id') IN (${ids.map((_, i) => `$${i + 2}`).join(', ')}))`
            : probes.map((_, i) => `${source.blocks} @> $${i + 1}::jsonb`).join(' OR ');
        let tenantClause = '';
        if (sourceTenant) {
          probes.push(sourceTenant.tenantId);
          tenantClause = ` AND ${tenantColQuoted(source)} = $${probes.length}`;
        }
        const rows = (
          await host.query(
            `SELECT ${sql.text(source.row)} AS holder, ${source.id} AS message FROM ${source.table} WHERE (${conditions}) AND ${source.state} IN ('posted', 'interrupted')${tenantClause} ORDER BY ${source.id} DESC LIMIT ${MAX_SCAN}`,
            probes
          )
        ).rows;
        for (const r of rows) found.push({ table, key: wireKey(source.uuid, String(r.holder)), via: 'comment', message: Number(r.message), at: Number(r.message) });
      }
      // Which of them the reader sees, through each holder's repository.
      const byTable = new Map<string, string[]>();
      for (const f of found) byTable.set(f.table, [...new Set([...(byTable.get(f.table) ?? []), f.key])]);
      const seen = new Map<string, Set<string>>();
      let holders = 0;
      let visible = 0;
      for (const [table, keys] of byTable) {
        const member = definition.holders[table]?.member ?? definition.comments?.[table]?.member ?? definition.targets[table]?.member;
        const keep = member ? await visibleKeys(host, member, keys) : new Set<string>();
        seen.set(table, keep);
        holders += keys.length;
        visible += keys.filter(k => keep.has(k)).length;
      }
      const items: Backlink[] = [];
      for (const f of found.sort((a, b) => b.at - a.at)) {
        if (items.length >= limit) break;
        if (!seen.get(f.table)?.has(f.key)) continue;
        items.push({ table: f.table, key: f.key, via: f.via, ...(f.role !== undefined ? { role: f.role } : {}), ...(f.message !== undefined ? { message: f.message } : {}) });
      }
      // Only the owner of a row whose audience is not everyone hears how many
      // rows they cannot see point at it (D156).
      const sees = host.sees();
      if (sees !== 'all' && sees.kind !== 'link' && target.owner && target.restricted && holders > visible) {
        // A row of a table with public rows or links names the members when
        // each of them sees it, which is no restriction to a member and is
        // one to a guest (#1360).
        let restricted = `${target.restricted} IS NOT NULL`;
        if (target.members && isMember(sees)) {
          targetArgs.push(MEMBERS_PRINCIPAL);
          const members = `$${targetArgs.length}`;
          restricted += host.dialect === 'sqlite' ? ` AND NOT EXISTS (SELECT 1 FROM json_each(${target.restricted}) WHERE json_each.value = ${members})` : ` AND NOT (${members}::uuid = ANY(${target.restricted}))`;
        }
        const own = (await host.query(`SELECT ${sql.text(target.owner)} AS owner, ${restricted} AS restricted FROM ${target.table} WHERE ${targetWhere}`, targetArgs)).rows[0];
        if (truthOf(own?.restricted) && sameSubject(String(own?.owner ?? ''), sees.subject)) return { items, hidden: holders - visible };
      }
      return { items };
    },
  };
}

// ---- attachments ----

/** Default maximum byte size eligible for synchronous inline sanitization (#933): 10 MiB. */
const DEFAULT_INLINE_SANITIZE_MAX_BYTES = 10 * 1024 * 1024;

/** The columns of a file, each named as attachment reads it, those read as text cast in sql's words. */
function attachmentColumnsOf(holder: AttachmentsHolderDefinition, sql: Sql): string {
  const cols = [
    `${sql.text('id')} AS id`,
    `${sql.text(holder.row)} AS row_key`,
    '"name"',
    '"media_type"',
    `${sql.text('"size"')} AS size`,
    '"content_hash"',
    '"object_key"',
    '"caption"',
    '"state"',
    `${sql.text('"uploaded_by"')} AS uploaded_by`,
    '"uploaded_at"',
    '"expires_at"',
    '"filed_from"',
    '"extraction"',
    '"extracted_text"',
    '"preview"',
    '"preview_object"',
  ];
  if (holder.mediaColumns) {
    cols.push('"sniffed_media_type"', '"width"', '"height"', '"blurhash"', '"sanitized"', '"derivatives"');
  }
  return cols.join(', ');
}

function parseAttachmentState(raw: unknown): AttachmentState {
  switch (raw) {
    case 'ready':
    case 'processing':
    case 'failed':
    case 'pending':
      return raw;
    default:
      return 'pending';
  }
}

function parseDerivatives(raw: unknown): Record<string, AttachmentDerivative> | undefined {
  if (raw == null) return undefined;
  const parsed = typeof raw === 'string' ? (JSON.parse(raw) as unknown) : raw;
  if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) return undefined;
  const out: Record<string, AttachmentDerivative> = {};
  for (const [k, v] of Object.entries(parsed as Record<string, unknown>)) {
    if (v && typeof v === 'object') {
      const d = v as Record<string, unknown>;
      out[k] = {
        key: String(d.key ?? ''),
        width: Number(d.width ?? 0),
        height: Number(d.height ?? 0),
        mediaType: String(d.mediaType ?? ''),
        size: Number(d.size ?? 0),
      };
    }
  }
  return Object.keys(out).length > 0 ? out : undefined;
}

/** Whether a declaration's mediaTypes admit mediaType: each is a type/subtype, a family's type/* or any type's; none admits any. */
export function mediaTypeAllowed(allowed: readonly string[] | undefined, mediaType: string): boolean {
  if (!allowed || allowed.length === 0) return true;
  const family = mediaType.split('/')[0];
  return allowed.some(one => one === mediaType || one === '*/*' || (one.endsWith('/*') && one.slice(0, -2) === family));
}

/**
 * Whether name is a file's name (D154): 1 to 255 Unicode code points, as
 * every length counts them (D14, amended) and the Go runtime does, not
 * UTF-16 units; none of them a slash, a backslash or a control character
 * (U+0000 to U+001F, U+007F); and not white space alone, Unicode's
 * White_Space as Go's strings.TrimSpace reads it.
 * runtime/http/testdata/attachments_parity.json holds the vectors both run.
 */
export function isFileName(name: unknown): boolean {
  if (typeof name !== 'string') return false;
  const length = [...name].length;
  // biome-ignore lint/suspicious/noControlCharactersInRegex: a file's name holds no control character
  return length >= 1 && length <= 255 && !/[/\\\u0000-\u001f\u007f]/u.test(name) && !/^\p{White_Space}*$/u.test(name);
}

function checkName(name: string): void {
  if (!isFileName(name)) {
    throw new RowFeatureError('invalid', `a file's name is 1 to 255 characters with no /, \\ or control character, not ${JSON.stringify(name)}`);
  }
}

function isContentBucket(bucket: AttachmentsBucket): bucket is ContentBucket {
  return 'raw' in bucket && typeof bucket.has === 'function';
}

function rawBucketOf(bucket: AttachmentsBucket): Bucket {
  return isContentBucket(bucket) ? bucket.raw : bucket;
}

function attachmentsOf(host: RowFeatureHost): Attachments {
  const definition = host.attachments!;
  const sql = sqlOf(host);
  const attachmentColumns = (holder: AttachmentsHolderDefinition): string => attachmentColumnsOf(holder, sql);
  const holderOf = (table: string): AttachmentsHolderDefinition => {
    const holder = definition.holders[table];
    if (!holder) throw new RowFeatureError('not_a_holder', `${table} holds no files: it is no @attachments table`, { table });
    return holder;
  };
  const attachment = (table: string, holder: AttachmentsHolderDefinition, row: Record<string, unknown>): Attachment => {
    const derivatives = holder.mediaColumns ? parseDerivatives(row.derivatives) : undefined;
    return {
      id: uuidFromDb(row.id),
      table,
      key: wireKey(holder.uuid, String(row.row_key)),
      name: String(row.name),
      mediaType: String(row.media_type),
      size: Number(row.size),
      contentHash: String(row.content_hash),
      objectKey: String(row.object_key),
      ...(row.caption != null ? { caption: String(row.caption) } : {}),
      state: parseAttachmentState(row.state),
      ...(row.uploaded_by ? { uploadedBy: uuidFromDb(row.uploaded_by) } : {}),
      uploadedAt: timeOf(row.uploaded_at),
      ...(row.expires_at ? { expiresAt: timeOf(row.expires_at) } : {}),
      ...(row.filed_from != null ? { filedFrom: String(row.filed_from) } : {}),
      extraction: String(row.extraction) as ProcessingState,
      ...(row.extracted_text != null ? { extractedText: String(row.extracted_text) } : {}),
      preview: String(row.preview) as ProcessingState,
      ...(row.preview_object != null ? { previewObject: String(row.preview_object) } : {}),
      ...(holder.mediaColumns && row.sniffed_media_type != null ? { sniffedMediaType: String(row.sniffed_media_type) } : {}),
      ...(holder.mediaColumns && row.width != null ? { width: Number(row.width) } : {}),
      ...(holder.mediaColumns && row.height != null ? { height: Number(row.height) } : {}),
      ...(holder.mediaColumns && row.blurhash != null ? { blurhash: String(row.blurhash) } : {}),
      ...(holder.mediaColumns && row.sanitized != null ? { sanitized: truthOf(row.sanitized) } : {}),
      ...(derivatives ? { derivatives } : {}),
    };
  };
  /** The file, read as the system, once the reader sees its row; not found for either. */
  const read = async (h: RowFeatureHost, file: FileRef, lockRow = ''): Promise<{ holder: AttachmentsHolderDefinition; file: Attachment }> => {
    const holder = holderOf(file.table);
    const holderTenant = tenantForRead(h, holder);
    const id = uuidValue(file.id) === undefined ? undefined : uuidToDb(file.id);
    let row: Record<string, unknown> | undefined;
    if (id !== undefined) {
      const args: unknown[] = [id];
      let where = 'id = $1';
      if (holderTenant) {
        args.push(holderTenant.tenantId);
        where += ` AND ${tenantColQuoted(holder)} = $${args.length}`;
      }
      row = (await h.query(`SELECT ${attachmentColumns(holder)} FROM ${holder.table} WHERE ${where}${lockRow}`, args)).rows[0];
    }
    if (!row) throw h.notFound(`${file.table} holds no file ${file.id}`);
    const found = attachment(file.table, holder, row);
    if (!(await visibleKeys(h, holder.member, [found.key])).has(found.key)) throw h.notFound(`${file.table} holds no file ${file.id}`);
    return { holder, file: found };
  };
  /** read for a change of the file, which needs its reader to be able to write its row. */
  const readToWrite = async (h: RowFeatureHost, ref: FileRef, lockRow = ''): Promise<{ holder: AttachmentsHolderDefinition; file: Attachment }> => {
    const found = await read(h, ref, lockRow);
    await h.requireWrite(found.holder.member, found.file.key);
    return found;
  };
  /** Holds one more file of size to the row's bounds, under the row's lock: the declaration's media types and bounds. */
  const admit = async (h: RowFeatureHost, holder: AttachmentsHolderDefinition, row: RowRef, mediaType: string, size: number): Promise<void> => {
    if (!mediaTypeAllowed(holder.mediaTypes, mediaType)) {
      throw new RowFeatureError('media_type', `${row.table} holds files of ${holder.mediaTypes!.join(', ')}, and not ${mediaType}`, { mediaType, allowed: holder.mediaTypes });
    }
    if (size > holder.maxFileBytes) {
      throw new RowFeatureError('too_large', `a file of ${row.table} is at most ${holder.maxFileBytes} bytes, and this one is ${size}`, { size, max: holder.maxFileBytes });
    }
    const key = dbKey(holder.uuid, row.key);
    const holderTenant = tenantForWrite(h, holder);
    await lock(h, `attachments:${holder.table}:${key}`);
    const admitArgs: unknown[] = [key];
    let admitWhere = `${holder.row} = $1 AND ("state" IN ('ready', 'processing') OR "expires_at" > ${sql.now})`;
    if (holderTenant) {
      admitArgs.push(holderTenant.tenantId);
      admitWhere += ` AND ${tenantColQuoted(holder)} = $${admitArgs.length}`;
    }
    const held = (
      await h.query(
        `SELECT ${sql.int('count(*)')} AS files, ${sql.text('COALESCE(sum("size"), 0)')} AS bytes FROM ${holder.table} WHERE ${admitWhere}`,
        admitArgs
      )
    ).rows[0]!;
    if (Number(held.files) + 1 > holder.maxFiles) {
      throw new RowFeatureError('row_full', `${row.table} ${row.key} holds ${held.files} files, the most a row may`, { files: Number(held.files), max: holder.maxFiles });
    }
    if (Number(held.bytes) + size > holder.maxRowBytes) {
      throw new RowFeatureError('row_full', `${row.table} ${row.key}'s files hold ${held.bytes} bytes, and ${size} more would pass its ${holder.maxRowBytes}`, { bytes: Number(held.bytes), size, max: holder.maxRowBytes });
    }
  };
  const user = (h: RowFeatureHost): string | null => {
    const id = h.actingUser();
    return id === undefined ? null : uuidToDb(id);
  };

  const begin: Attachments['begin'] = (async (
    input: { readonly to: RowRef; readonly name: string; readonly mediaType: string; readonly size: number; readonly sha256: string; readonly caption?: string },
    options: { readonly bucket: AttachmentsBucket; readonly expiresInSeconds?: number }
  ): Promise<{ readonly attachment: Attachment; readonly upload?: Upload }> => {
    const holder = holderOf(input.to.table);
    checkName(input.name);
    if (typeof input.mediaType !== 'string' || !MEDIA_TYPE.test(input.mediaType)) {
      throw new RowFeatureError('invalid', `a file's media type is type/subtype in lower case with no parameters, not ${JSON.stringify(input.mediaType)}`);
    }
    if (!Number.isSafeInteger(input.size) || input.size < 0) throw new RowFeatureError('invalid', `a file's size is a whole number of bytes, not ${input.size}`);
    if (typeof input.sha256 !== 'string' || !SHA256_HEX.test(input.sha256)) {
      throw new RowFeatureError('invalid', 'a file\'s sha256 is the SHA-256 of its bytes, 64 lowercase hex digits');
    }
    const seconds = options.expiresInSeconds ?? DEFAULT_UPLOAD_SECONDS;
    if (!Number.isInteger(seconds) || seconds < 1 || seconds > MAX_UPLOAD_SECONDS) {
      throw new RowFeatureError('invalid', `an upload's URL lives 1 to ${MAX_UPLOAD_SECONDS} seconds, not ${seconds}`);
    }
    const content = isContentBucket(options.bucket) ? options.bucket : undefined;
    const raw = rawBucketOf(options.bucket);
    const objectKey = content ? contentObjectName(input.sha256) : `attachments/${crypto.randomUUID()}`;
    const expiresAt = new Date(Date.now() + seconds * 1000);
    const holderTenant = tenantForWrite(host, holder);
    const { created, ready } = await host.transaction(async h => {
      await mustWrite(h, input.to, holder.member);
      await admit(h, holder, input.to, input.mediaType, input.size);
      const needsMediaPipeline = Boolean(holder.sanitize?.stripExif || holder.derivatives?.blurhash || (holder.derivatives?.thumbnails?.length ?? 0) > 0);
      if (content && !needsMediaPipeline) {
        await lock(h, `attachment-object:${objectKey}`);
        if (await content.has(input.sha256)) {
          const existing = await raw.head(objectKey);
          if (existing !== undefined && existing.size === input.size) {
            const readyCols = `${holder.row}, "name", "media_type", "size", "content_hash", "object_key", "caption", "state", "uploaded_by", "expires_at", "extraction"${holderTenant ? `, ${tenantColQuoted(holder)}` : ''}`;
            const readyVals: unknown[] = [dbKey(holder.uuid, input.to.key), input.name, input.mediaType, String(input.size), input.sha256, objectKey, input.caption ?? null, user(h)];
            if (holderTenant) readyVals.push(holderTenant.tenantId);
            const row = (
              await h.query(
                `INSERT INTO ${holder.table} (${readyCols})
                 VALUES ($1, $2, $3, $4, $5, $6, $7, 'ready', $8, NULL, 'pending'${holderTenant ? ', $9' : ''}) RETURNING ${attachmentColumns(holder)}`,
                readyVals
              )
            ).rows[0]!;
            return { created: attachment(input.to.table, holder, row), ready: true };
          }
        }
      }
      const pendingCols = `${holder.row}, "name", "media_type", "size", "content_hash", "object_key", "caption", "state", "uploaded_by", "expires_at"${holderTenant ? `, ${tenantColQuoted(holder)}` : ''}`;
      const pendingVals: unknown[] = [dbKey(holder.uuid, input.to.key), input.name, input.mediaType, String(input.size), input.sha256, objectKey, input.caption ?? null, user(h), expiresAt];
      if (holderTenant) pendingVals.push(holderTenant.tenantId);
      const row = (
        await h.query(
          `INSERT INTO ${holder.table} (${pendingCols})
           VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending', $8, $9${holderTenant ? ', $10' : ''}) RETURNING ${attachmentColumns(holder)}`,
          pendingVals
        )
      ).rows[0]!;
      // An upload never completed is released once its URL has expired.
      const relVals: unknown[] = [objectKey, input.sha256, new Date(expiresAt.getTime() + RELEASE_GRACE_SECONDS * 1000)];
      if (holderTenant) relVals.push(holderTenant.tenantId);
      await h.query(
        `INSERT INTO ${holder.released} ("object_key", "content_hash", "reason", "due_at"${holderTenant ? `, ${tenantColQuoted(holder)}` : ''}) VALUES ($1, $2, 'expired', $3${holderTenant ? ', $4' : ''})`,
        relVals
      );
      return { created: attachment(input.to.table, holder, row), ready: false };
    });
    if (ready) return { attachment: created };
    const url = await raw.signedUrl(objectKey, { method: 'PUT', expiresInSeconds: seconds, contentType: input.mediaType });
    return { attachment: created, upload: { url, method: 'PUT', headers: { 'content-type': input.mediaType }, expiresAt } };
  }) as Attachments['begin'];

  // A failed file records the source key but no longer needs the bytes.
  const objectRefs = async (objectKey: string): Promise<number> => {
    let held = 0;
    for (const h of Object.values(definition.holders)) {
      const { rows } = await host.query(
        `SELECT ${sql.int('count(*)')} AS n FROM ${h.table} WHERE "object_key" = $1 AND "state" <> 'failed'`,
        [objectKey],
      );
      held += Number(rows[0]!.n);
    }
    return held;
  };

  const deleteIfUnreferenced = async (raw: Bucket, objectKey: string): Promise<void> => {
    if (await objectRefs(objectKey) !== 0) return;
    try {
      await raw.delete(objectKey);
    } catch (error) {
      if (!(error instanceof ObjectNotFoundError)) throw error;
    }
  };

  /** Collects every deterministic derivative key declared across all holders for objectKey. */
  const derivativeKeysOf = (objectKey: string, extra?: readonly string[]): string[] => {
    const keys = new Set<string>([objectKey, previewObjectOf(objectKey)]);
    for (const h of Object.values(definition.holders)) {
      for (const thumb of h.derivatives?.thumbnails ?? []) {
        keys.add(derivativeObjectOf(objectKey, thumb.name, thumb.format));
      }
    }
    for (const k of extra ?? []) {
      if (k) keys.add(k);
    }
    return [...keys];
  };

  return {
    holds(table) {
      return Object.hasOwn(definition.holders, table);
    },

    holder(table) {
      return definition.holders[table];
    },

    begin,
    objectRefs,

    async complete(ref, options) {
      const { holder, file } = await readToWrite(host, ref);
      const holderTenant = tenantForRead(host, holder);
      if (file.state !== 'pending') throw new RowFeatureError('not_pending', `file ${ref.id} is ${file.state}, not an upload under way`, { state: file.state });
      if (!file.expiresAt || file.expiresAt.getTime() <= Date.now()) throw new RowFeatureError('expired', `the upload of file ${ref.id} expired at ${file.expiresAt?.toISOString()}`);
      const raw = rawBucketOf(options.bucket);
      const content = isContentBucket(options.bucket) ? options.bucket : undefined;
      let got;
      try {
        got = await raw.get(file.objectKey);
      } catch (error) {
        if (error instanceof ObjectNotFoundError) throw new RowFeatureError('not_uploaded', `the bucket holds no bytes of file ${ref.id} yet`);
        throw error;
      }
      const needsSanitize = Boolean(holder.sanitize?.stripExif);
      const needsDerivatives = Boolean(holder.derivatives?.blurhash || (holder.derivatives?.thumbnails?.length ?? 0) > 0);
      const processorsList: FileProcessor[] = [
        ...(options.processor ? [options.processor] : []),
        ...(options.processors ?? []),
      ];
      const inlineMax = options.inlineSanitizeMaxBytes ?? DEFAULT_INLINE_SANITIZE_MAX_BYTES;
      const canInline = (needsSanitize || needsDerivatives) && processorsList.length > 0 && !holder.derivatives?.queue && file.size <= inlineMax;
      const captureLimit = canInline ? file.size : holder.verifyMagicBytes || holder.sanitize || holder.mediaColumns ? SNIFF_HEADER_BYTES : 0;
      const { hash, size, head: capturedHead } = await sha256Stream(got.body, file.size, captureLimit);
      const head = capturedHead ?? new Uint8Array(0);
      const idArgs: unknown[] = [uuidToDb(file.id)];
      let idWhere = `id = $1 AND "state" = 'pending'`;
      if (holderTenant) {
        idArgs.push(holderTenant.tenantId);
        idWhere += ` AND ${tenantColQuoted(holder)} = $${idArgs.length}`;
      }
      // scoped puts a statement's own arguments ahead of the file's id and
      // tenant filter, renumbering idWhere's placeholders after them.
      const scoped = (args: unknown[]): { where: string; args: unknown[] } => ({
        where: idWhere.replace(/\$(\d+)/g, (_, n: string) => `$${Number(n) + args.length}`),
        args: [...args, ...idArgs],
      });
      if (size !== file.size || hash !== file.contentHash) {
        // The bytes are not the file begin declared: the file goes, and its
        // object with it, once the released message's worker runs.
        await host.query(`DELETE FROM ${holder.table} WHERE ${idWhere}`, idArgs);
        throw new RowFeatureError('mismatch', `the bytes uploaded for file ${ref.id} are not the ones its upload declared`, {
          size: { declared: file.size, uploaded: size },
          sha256: { declared: file.contentHash, uploaded: size > file.size ? undefined : hash },
        });
      }

      // 1. Magic-byte verification (#933).
      let sniffedMediaType: string | undefined;
      if (holder.verifyMagicBytes || holder.sanitize || holder.mediaColumns) {
        sniffedMediaType = sniffMediaType(head);
      }
      if (holder.verifyMagicBytes && sniffedMediaType !== undefined) {
        const compatible = isSniffedMediaTypeCompatible(file.mediaType, sniffedMediaType, holder.mediaTypes);
        const svgBlocked =
          (file.mediaType === 'image/svg+xml' || sniffedMediaType === 'image/svg+xml') &&
          holder.sanitize?.rejectSvgScripts !== false &&
          hasSvgActiveContent(head);
        if (!compatible || svgBlocked) {
          await host.query(`DELETE FROM ${holder.table} WHERE ${idWhere}`, idArgs);
          await deleteIfUnreferenced(raw, file.objectKey);
          throw new RowFeatureError(
            'media_type_mismatch',
            svgBlocked
              ? `SVG upload for file ${ref.id} contains active script content and was rejected`
              : `uploaded bytes for file ${ref.id} sniffed as ${sniffedMediaType}, which does not match declared ${file.mediaType}`,
            {
              declared: file.mediaType,
              sniffed: sniffedMediaType,
              ...(holder.mediaTypes ? { allowed: holder.mediaTypes } : {}),
              ...(svgBlocked ? { reason: 'svg_script_rejected' } : {}),
            }
          );
        }
      }

      // 2. Pre-decode header-only decompression-bomb check (#933).
      const dims = head.byteLength > 0 ? readImageDimensions(head) : null;
      let width: number | undefined = dims?.width;
      let height: number | undefined = dims?.height;
      const maxPixels = holder.sanitize?.maxImagePixels ?? (holder.sanitize ? DEFAULT_MAX_IMAGE_PIXELS : undefined);
      if (dims && maxPixels !== undefined && BigInt(dims.width) * BigInt(dims.height) > BigInt(maxPixels)) {
        await host.query(`DELETE FROM ${holder.table} WHERE ${idWhere}`, idArgs);
        await deleteIfUnreferenced(raw, file.objectKey);
        throw new RowFeatureError(
          'image_too_large',
          `image dimensions ${dims.width}x${dims.height} exceed maxImagePixels limit of ${maxPixels}`,
          { width: dims.width, height: dims.height, pixels: dims.width * dims.height, maxImagePixels: maxPixels }
        );
      }

      // 3. Inline sanitization & derivatives vs async processing staging (#933).
      let finalObjectKey = file.objectKey;
      let finalMediaType = file.mediaType;
      let finalSize = file.size;
      let finalHash = file.contentHash;
      let blurhash: string | undefined;
      let sanitized = false;
      let derivativesMap: Record<string, AttachmentDerivative> | undefined;
      let replacedObjectKey: string | undefined;

      if (needsSanitize || needsDerivatives) {
        const readers = processorsList.filter(p => readsMediaType(p.mediaTypes, file.mediaType));
        if (canInline && readers.length > 0) {
          let workingBytes = head;
          if (needsSanitize) {
            const sanResult = await stripMetadata(
              readers,
              { mediaType: finalMediaType, bytes: workingBytes, name: file.name },
              { canonicalizeMp4: holder.sanitize?.canonicalizeMp4, maxImagePixels: maxPixels },
            );
            if (!sanResult) {
              await host.query(`DELETE FROM ${holder.table} WHERE ${idWhere}`, idArgs);
              await deleteIfUnreferenced(raw, file.objectKey);
              throw new RowFeatureError('sanitize_failed', `no file processor sanitizes ${finalMediaType}`);
            }
            const newKey = content ? contentObjectName(sanResult.sha256) : `attachments/${crypto.randomUUID()}`;
            await raw.put(newKey, sanResult.bytes, { contentType: sanResult.mediaType });
            const oldKey = finalObjectKey;
            finalObjectKey = newKey;
            finalMediaType = sanResult.mediaType;
            finalSize = sanResult.bytes.byteLength;
            finalHash = sanResult.sha256;
            workingBytes = sanResult.bytes;
            sanitized = true;
            if (sanResult.metadata.width !== undefined) width = sanResult.metadata.width;
            if (sanResult.metadata.height !== undefined) height = sanResult.metadata.height;
            if (sanResult.metadata.blurhash !== undefined) blurhash = sanResult.metadata.blurhash;
            if (oldKey !== newKey) {
              replacedObjectKey = oldKey;
            }
          }
          if (holder.derivatives?.blurhash && blurhash === undefined) {
            for (const p of readers) {
              if (!p.inspect) continue;
              const meta = await p.inspect({ mediaType: finalMediaType, bytes: workingBytes, name: file.name }, { blurhash: true });
              if (meta) {
                if (meta.width !== undefined) width = meta.width;
                if (meta.height !== undefined) height = meta.height;
                if (meta.blurhash !== undefined) blurhash = meta.blurhash;
                break;
              }
            }
          }
          if (holder.derivatives?.thumbnails && holder.derivatives.thumbnails.length > 0) {
            const made: Record<string, AttachmentDerivative> = {};
            for (const thumb of holder.derivatives.thumbnails) {
              for (const p of readers) {
                const preview = await p.preview(
                  { mediaType: finalMediaType, bytes: workingBytes, name: file.name },
                  { maxWidth: thumb.maxWidth, maxHeight: thumb.maxHeight, format: thumb.format }
                );
                if (preview) {
                  const key = derivativeObjectOf(finalObjectKey, thumb.name, thumb.format);
                  await raw.put(key, preview.bytes, { contentType: preview.mediaType });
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
            if (Object.keys(made).length > 0) derivativesMap = made;
          }
        } else {
          // Stage into state = 'processing' so unsanitized bytes are never downloadable.
          const row = holder.mediaColumns
            ? (
                await (async () => {
                  const q = scoped([sniffedMediaType ?? null, width ?? null, height ?? null]);
                  return host.query(
                    `UPDATE ${holder.table} SET "state" = 'processing', "expires_at" = NULL, "uploaded_at" = ${sql.now}, "sniffed_media_type" = $1, "width" = $2, "height" = $3 WHERE ${q.where} RETURNING ${attachmentColumns(holder)}`,
                    q.args
                  );
                })()
              ).rows[0]
            : (
                await host.query(
                  `UPDATE ${holder.table} SET "state" = 'processing', "expires_at" = NULL, "uploaded_at" = ${sql.now} WHERE ${idWhere} RETURNING ${attachmentColumns(holder)}`,
                  idArgs
                )
              ).rows[0];
          if (!row) throw new RowFeatureError('not_pending', `file ${ref.id} is no longer an upload under way`);
          if (holder.derivatives?.queue) {
            await host.query(
              `INSERT INTO ${holder.derivatives.queue} ("table_name", "attachment_id", "object_key", "media_type") VALUES ($1, $2, $3, $4)`,
              [ref.table, file.id, file.objectKey, file.mediaType]
            );
            if (holder.derivatives.queueName) {
              wakeAfterEnqueue(queueWakeKey(host.database, holder.derivatives.queueName));
            }
          }
          return attachment(ref.table, holder, row);
        }
      }

      const row = holder.mediaColumns
        ? (
            await (async () => {
              const q = scoped([
                finalObjectKey,
                finalMediaType,
                String(finalSize),
                finalHash,
                sniffedMediaType ?? null,
                width ?? null,
                height ?? null,
                blurhash ?? null,
                host.dialect === 'sqlite' ? (sanitized ? 1 : 0) : sanitized,
                derivativesMap ? JSON.stringify(derivativesMap) : null,
              ]);
              return host.query(
                `UPDATE ${holder.table} SET "state" = 'ready', "expires_at" = NULL, "uploaded_at" = ${sql.now}, "extraction" = 'pending', "object_key" = $1, "media_type" = $2, "size" = $3, "content_hash" = $4, "sniffed_media_type" = $5, "width" = $6, "height" = $7, "blurhash" = $8, "sanitized" = $9, "derivatives" = $10 WHERE ${q.where} RETURNING ${attachmentColumns(holder)}`,
                q.args
              );
            })()
          ).rows[0]
        : (
            await host.query(
              `UPDATE ${holder.table} SET "state" = 'ready', "expires_at" = NULL, "uploaded_at" = ${sql.now}, "extraction" = 'pending' WHERE ${idWhere} RETURNING ${attachmentColumns(holder)}`,
              idArgs
            )
          ).rows[0];
      if (!row) throw new RowFeatureError('not_pending', `file ${ref.id} is no longer an upload under way`);
      if (replacedObjectKey !== undefined) {
        await deleteIfUnreferenced(raw, replacedObjectKey);
      }
      if (holder.searchQueue) wakeAfterEnqueue(queueWakeKey(host.database, holder.searchQueue));
      return attachment(ref.table, holder, row);
    },

    async finishProcessing(input) {
      const holder = holderOf(input.table);
      const idDb = uuidToDb(input.id);
      const sets: string[] = [`"state" = $2`];
      const values: unknown[] = [idDb, input.state];
      if (input.state === 'ready') {
        sets.push(`"extraction" = 'pending'`);
      }
      const push = (col: string, val: unknown) => {
        values.push(val);
        sets.push(`${col} = $${values.length}`);
      };
      if (input.objectKey !== undefined) push('"object_key"', input.objectKey);
      if (input.mediaType !== undefined) push('"media_type"', input.mediaType);
      if (input.size !== undefined) push('"size"', String(input.size));
      if (input.contentHash !== undefined) push('"content_hash"', input.contentHash);
      if (holder.mediaColumns) {
        if (input.sniffedMediaType !== undefined) push('"sniffed_media_type"', input.sniffedMediaType);
        if (input.width !== undefined) push('"width"', input.width);
        if (input.height !== undefined) push('"height"', input.height);
        if (input.blurhash !== undefined) push('"blurhash"', input.blurhash);
        if (input.sanitized !== undefined) push('"sanitized"', host.dialect === 'sqlite' ? (input.sanitized ? 1 : 0) : input.sanitized);
        if (input.derivatives !== undefined) push('"derivatives"', JSON.stringify(input.derivatives));
      }
      const row = (
        await host.query(
          `UPDATE ${holder.table} SET ${sets.join(', ')} WHERE id = $1 AND "state" = 'processing' RETURNING ${attachmentColumns(holder)}`,
          values
        )
      ).rows[0];
      if (!row) throw host.notFound(`${input.table} holds no processing file ${input.id}`);
      if (input.state === 'ready' && holder.searchQueue) {
        wakeAfterEnqueue(queueWakeKey(host.database, holder.searchQueue));
      }
      return attachment(input.table, holder, row);
    },

    async list(row) {
      const holder = holderOf(row.table);
      const holderTenant = tenantForRead(host, holder);
      await mustSee(host, row, holder.member);
      const args: unknown[] = [dbKey(holder.uuid, row.key)];
      let where = `${holder.row} = $1 AND "state" = 'ready'`;
      if (holderTenant) {
        args.push(holderTenant.tenantId);
        where += ` AND ${tenantColQuoted(holder)} = $${args.length}`;
      }
      const rows = (
        await host.query(`SELECT ${attachmentColumns(holder)} FROM ${holder.table} WHERE ${where} ORDER BY "uploaded_at", id`, args)
      ).rows;
      return rows.map(r => attachment(row.table, holder, r));
    },

    async get(ref) {
      return (await read(host, ref)).file;
    },

    async download(ref, options) {
      const { holder, file } = await read(host, ref);
      const holderTenant = tenantForRead(host, holder);
      if (file.state === 'processing') {
        throw new RowFeatureError('attachment_processing', `file ${ref.id} is still being processed and cannot be downloaded yet`, { state: file.state });
      }
      if (file.state !== 'ready') throw new RowFeatureError('not_ready', `file ${ref.id} is still being uploaded`, { state: file.state });
      const seconds = options.expiresInSeconds ?? DEFAULT_UPLOAD_SECONDS;
      let targetKey = file.objectKey;
      let signedVariant: string | undefined;
      if (options.variant) {
        const deriv = file.derivatives?.[options.variant];
        if (deriv) {
          targetKey = deriv.key;
          signedVariant = options.variant;
        } else if (options.variant === 'preview' && file.previewObject) {
          targetKey = file.previewObject;
          signedVariant = options.variant;
        } else {
          throw host.notFound(`file ${ref.id} has no variant ${options.variant}`);
        }
      }
      const url = await rawBucketOf(options.bucket).signedUrl(targetKey, { method: 'GET', expiresInSeconds: seconds });
      // A file's first view asks its preview (D154): most files are never
      // viewed, so none is made at upload.
      let viewed = file;
      if (file.preview === 'none') {
        const args: unknown[] = [uuidToDb(file.id)];
        let where = `id = $1 AND "preview" = 'none'`;
        if (holderTenant) {
          args.push(holderTenant.tenantId);
          where += ` AND ${tenantColQuoted(holder)} = $${args.length}`;
        }
        const row = (
          await host.query(`UPDATE ${holder.table} SET "preview" = 'pending' WHERE ${where} RETURNING ${attachmentColumns(holder)}`, args)
        ).rows[0];
        if (row) viewed = attachment(ref.table, holder, row);
      }
      return { url, expiresAt: new Date(Date.now() + seconds * 1000), attachment: viewed, ...(signedVariant ? { variant: signedVariant } : {}) };
    },

    async caption(ref) {
      if (ref.caption !== null && (typeof ref.caption !== 'string' || ref.caption.length > 2000)) {
        throw new RowFeatureError('invalid', 'a caption is a string of at most 2000 characters, or null');
      }
      const { holder, file } = await readToWrite(host, ref);
      const holderTenant = tenantForRead(host, holder);
      const args: unknown[] = [uuidToDb(file.id), ref.caption];
      let where = 'id = $1';
      if (holderTenant) {
        args.push(holderTenant.tenantId);
        where += ` AND ${tenantColQuoted(holder)} = $${args.length}`;
      }
      const row = (await host.query(`UPDATE ${holder.table} SET "caption" = $2 WHERE ${where} RETURNING ${attachmentColumns(holder)}`, args)).rows[0]!;
      return attachment(ref.table, holder, row);
    },

    async detach(ref) {
      const { holder, file } = await readToWrite(host, ref);
      const holderTenant = tenantForRead(host, holder);
      const args: unknown[] = [uuidToDb(file.id)];
      let where = 'id = $1';
      if (holderTenant) {
        args.push(holderTenant.tenantId);
        where += ` AND ${tenantColQuoted(holder)} = $${args.length}`;
      }
      const { rowCount } = await host.query(`DELETE FROM ${holder.table} WHERE ${where}`, args);
      if (rowCount > 0 && holder.searchQueue) wakeAfterEnqueue(queueWakeKey(host.database, holder.searchQueue));
    },

    async file(input) {
      appRole(input.role);
      const to = holderOf(input.to.table);
      const toTenant = tenantForWrite(host, to);
      let fromQueue: string | undefined;
      const filed = await host.transaction(async h => {
        const { holder: from, file } = await readToWrite(h, input, sql.forShare);
        const fromTenant = tenantForRead(h, from);
        fromQueue = from.searchQueue;
        if (file.state === 'processing') throw new RowFeatureError('attachment_processing', `file ${input.id} is still being processed`, { state: file.state });
        if (file.state !== 'ready') throw new RowFeatureError('not_ready', `file ${input.id} is still being uploaded`);
        await mustWrite(h, input.to, to.member);
        await admit(h, to, input.to, file.mediaType, file.size);
        await lock(h, `attachment-object:${file.objectKey}`);
        const filedFrom = `${input.table}:${file.key}:${file.id}`;
        const copyMedia = Boolean(from.mediaColumns && to.mediaColumns);
        const mediaCols = copyMedia ? ', "sniffed_media_type", "width", "height", "blurhash", "sanitized", "derivatives"' : '';
        const copyArgs: unknown[] = [dbKey(to.uuid, input.to.key), user(h), filedFrom, uuidToDb(file.id)];
        let extraCol = '';
        let extraSel = '';
        if (toTenant) {
          copyArgs.push(toTenant.tenantId);
          extraCol = `, ${tenantColQuoted(to)}`;
          extraSel = `, $${copyArgs.length}`;
        }
        let fromWhere = 'id = $4';
        if (fromTenant) {
          copyArgs.push(fromTenant.tenantId);
          fromWhere += ` AND ${tenantColQuoted(from)} = $${copyArgs.length}`;
        }
        const row = (
          await h.query(
            `INSERT INTO ${to.table} (${to.row}, "name", "media_type", "size", "content_hash", "object_key", "caption", "state", "uploaded_by", "filed_from", "extraction", "extracted_text", "preview", "preview_object"${mediaCols}${extraCol})
             SELECT $1, "name", "media_type", "size", "content_hash", "object_key", "caption", 'ready', $2, $3, "extraction", "extracted_text", "preview", "preview_object"${mediaCols}${extraSel} FROM ${from.table} WHERE ${fromWhere}
             RETURNING ${attachmentColumns(to)}`,
            copyArgs
          )
        ).rows[0]!;
        if (input.move) {
          const delArgs: unknown[] = [uuidToDb(file.id)];
          let delWhere = 'id = $1';
          if (fromTenant) {
            delArgs.push(fromTenant.tenantId);
            delWhere += ` AND ${tenantColQuoted(from)} = $${delArgs.length}`;
          }
          await h.query(`DELETE FROM ${from.table} WHERE ${delWhere}`, delArgs);
        }
        // The row the file was posted on points at the row it went to, so
        // that row lists it in its backlinks.
        const references = h.references?.holders[input.table];
        const target = h.references?.targets[input.to.table];
        if (references && target && (!references.tables || references.tables.includes(input.to.table))) {
          const targetTenant = tenantForRead(h, target);
          const refTenant = tenantForWrite(h, references);
          const tArgs: unknown[] = [dbKey(target.uuid, input.to.key)];
          let tWhere = `${target.key} = $1`;
          if (targetTenant) {
            tArgs.push(targetTenant.tenantId);
            tWhere += ` AND ${tenantColQuoted(target)} = $${tArgs.length}`;
          }
          const toKey = (await h.query(`SELECT ${sql.text(target.key)} AS key FROM ${target.table} WHERE ${tWhere}`, tArgs)).rows[0]?.key;
          const rVals: unknown[] = [dbKey(references.uuid, file.key), input.to.table, toKey, input.role ?? 'filed', user(h)];
          if (refTenant) {
            rVals.push(refTenant.tenantId);
            const tCol = tenantColQuoted(references);
            await h.query(
              `INSERT INTO ${references.table} (${references.row}, "target_table", "target_key", "role", "added_by", ${tCol}) VALUES ($1, $2, $3, $4, $5, $6)
               ON CONFLICT (${tCol}, ${references.row}, "target_table", "target_key", "role") DO NOTHING`,
              rVals
            );
          } else {
            await h.query(
              `INSERT INTO ${references.table} (${references.row}, "target_table", "target_key", "role", "added_by") VALUES ($1, $2, $3, $4, $5)
               ON CONFLICT (${references.row}, "target_table", "target_key", "role") DO NOTHING`,
              rVals
            );
          }
        }
        return attachment(input.to.table, to, row);
      });
      if (to.searchQueue) wakeAfterEnqueue(queueWakeKey(host.database, to.searchQueue));
      if (input.move && fromQueue && fromQueue !== to.searchQueue) wakeAfterEnqueue(queueWakeKey(host.database, fromQueue));
      return filed;
    },

    async release(message, options) {
      const objectKey = message.objectKey;
      if (typeof objectKey !== 'string' || objectKey === '') throw new RowFeatureError('invalid', 'a released message names its object');
      return host.transaction(async h => {
        await lock(h, `attachment-object:${objectKey}`);
        let held = 0;
        for (const holder of Object.values(definition.holders)) {
          const holderTenant = tenantForRead(h, holder);
          const args: unknown[] = [objectKey];
          const tenantCond = holderTenant ? (args.push(holderTenant.tenantId), ` AND ${tenantColQuoted(holder)} = $${args.length}`) : '';
          // An upload never completed goes once its URL has expired.
          await h.query(`DELETE FROM ${holder.table} WHERE "object_key" = $1 AND "state" = 'pending' AND "expires_at" <= ${sql.now}${tenantCond}`, args);
          held += Number((await h.query(`SELECT ${sql.int('count(*)')} AS n FROM ${holder.table} WHERE "object_key" = $1 AND "state" <> 'failed'${tenantCond}`, args)).rows[0]!.n);
        }
        if (held !== 0) return { deleted: false };
        const raw = rawBucketOf(options.bucket);
        for (const name of derivativeKeysOf(objectKey, message.derivativeKeys)) {
          try {
            await raw.delete(name);
          } catch (error) {
            if (!(error instanceof ObjectNotFoundError)) throw error;
          }
        }
        return { deleted: true };
      });
    },

    async pending(kind, options = {}) {
      const limit = limitOf(options.limit);
      const column = kind === 'preview' ? '"preview"' : '"extraction"';
      const args: unknown[] = [];
      const unions = Object.values(definition.holders).map(holder => {
        const holderTenant = tenantForRead(host, holder);
        const tenantCond = holderTenant ? (args.push(holderTenant.tenantId), ` AND ${tenantColQuoted(holder)} = $${args.length}`) : '';
        // Under the system bypass a tenant-scoped table's files of every
        // tenant are read, each named with its tenant, so the pass records
        // each file's result inside that tenant (#1080).
        const tenant = holder.tenantScoped && !holderTenant ? `CAST(${tenantColQuoted(holder)} AS TEXT)` : 'CAST(NULL AS TEXT)';
        return `SELECT "object_key", "media_type", "content_hash", "uploaded_at", ${tenant} AS "tenant" FROM ${holder.table} WHERE ${column} = 'pending' AND "state" = 'ready'${tenantCond}`;
      });
      // A transaction, so the active tenant or the bypass reaches row-level
      // security on Postgres.
      const rows = await host.transaction(
        async h =>
          (
            await h.query(
              `SELECT "object_key", min("media_type") AS media_type, min("content_hash") AS content_hash, "tenant" FROM (${unions.join(' UNION ALL ')}) AS files GROUP BY "object_key", "tenant" ORDER BY min("uploaded_at") LIMIT ${limit}`,
              args
            )
          ).rows
      );
      return rows.map(r => ({
        objectKey: String(r.object_key),
        mediaType: String(r.media_type),
        contentHash: String(r.content_hash),
        ...(r.tenant === null || r.tenant === undefined ? {} : { tenantId: String(r.tenant) }),
      }));
    },

    async processed(input) {
      const sets: string[] = [];
      const baseValues: unknown[] = [input.objectKey];
      if (input.extraction) {
        baseValues.push(input.extraction.state, input.extraction.text ?? null);
        sets.push(`"extraction" = $${baseValues.length - 1}`, `"extracted_text" = $${baseValues.length}`);
      }
      if (input.preview) {
        baseValues.push(input.preview.state, input.preview.object ?? null);
        sets.push(`"preview" = $${baseValues.length - 1}`, `"preview_object" = $${baseValues.length}`);
      }
      if (sets.length === 0) return 0;
      const woken = new Set<string>();
      // A transaction, so the active tenant or the bypass reaches row-level
      // security on Postgres.
      const n = await host.transaction(async h => {
        let touchedAll = 0;
        for (const holder of Object.values(definition.holders)) {
          const holderTenant = tenantForRead(h, holder);
          const values = [...baseValues];
          let where = '"object_key" = $1';
          if (holderTenant) {
            values.push(holderTenant.tenantId);
            where += ` AND ${tenantColQuoted(holder)} = $${values.length}`;
          }
          const touched = (await h.query(`UPDATE ${holder.table} SET ${sets.join(', ')} WHERE ${where}`, values)).rowCount;
          touchedAll += touched;
          if (touched > 0 && holder.searchQueue) woken.add(holder.searchQueue);
        }
        return touchedAll;
      });
      for (const queue of woken) wakeAfterEnqueue(queueWakeKey(host.database, queue));
      return n;
    },
  };
}
