import type { Bucket, ContentBucket } from './bucket.js';
import { behaviorCaller, type BehaviorCaller } from './behavior-routes.js';
import type { RequestContext } from './operation.js';
import { HttpProblem, forbidden, internal, notFound } from './problem.js';
import { calledOrm } from './orm.js';
import { uuidValue } from './uuid.js';

/*
The handlers of a generated router's row feature operations (#723, D154):
the routes the loader adds for an API's @rowFeatureOperations sets, which
run a table's references, backlinks and files through the database's
references and attachments (orm.references, orm.attachments in its
orm.ts), with no implementation method. The route runs every step an
implemented route runs (the service step, the end-user step and the
permission check of the operation's own permissions among them); the
handler then runs it through the repositories as the route's principal
(orm.as), so each read and write keeps to what the caller may read (D156)
and records who called, whichever copy of the runtime the repositories
were opened with: a reference to a row the caller cannot read is left out entirely,
a row the caller cannot read is the 404 of one that is not there, and only
the owner of a row whose audience is not everyone hears how many rows it
cannot see point at it. A change of a row's references or files needs what
an update of the row needs, and fileAttachment of the row it files onto
too: a caller who reads the row and lacks that level is refused with 403
forbidden, whose details.needs names the level (#1324).

A route that names one of the row's files reads it first: a file of
another row, or one that is not there, is the 404 of one that is not
there, so a caller who may read one row cannot reach another's files by
their ids. A file's upload and download sign a URL of the bucket
RouterOptions.attachmentsBucket holds, the one the set names.

A refusal of the declaration's rules (the runtime's RowFeatureError) is
the 422 problem of its code and details: table_not_allowed, too_many,
invalid, media_type, too_large, row_full, not_pending, expired,
not_uploaded, mismatch, not_ready and the rest; and the repositories'
NotFoundError the 404. The people a row's documents mention (#1348) are read
by a caller who may edit the row: one who only reads it is the 403 of the
repositories' AccessRefusedError. What the caller may do with the row
(#1400) is asked by whoever reads it, a share link alone among them. Any
other error is the server's own.

It imports nothing from pg or the repositories, so the main entry stays
free of them: it takes the repositories as a value, by the shape of what
it calls, and recognizes a refusal by its name, whichever copy of the
runtime threw it.
*/

/** The operations a @rowFeatureOperations set serves (ir.RowFeatureOperationNames). */
export type RowFeatureOperationName =
  | 'references'
  | 'addReference'
  | 'removeReference'
  | 'backlinks'
  | 'attachments'
  | 'beginUpload'
  | 'completeUpload'
  | 'download'
  | 'captionAttachment'
  | 'fileAttachment'
  | 'removeAttachment'
  | 'mentions'
  | 'access';

/** A row feature operation as the generated router carries it: the table, its key's path parameter and the operation. */
export interface RowFeatureOperation {
  readonly type: string;
  readonly key: string;
  readonly operation: RowFeatureOperationName;
}

/** A route's request as a row feature handler reads it. */
export interface RowFeatureRequest {
  readonly path: Readonly<Record<string, unknown>>;
  /** The query parameters, as the route's decoders read them. */
  readonly query?: Readonly<Record<string, unknown>>;
  /** The body, as the operation's input type's parser read it. */
  readonly input?: unknown;
}

interface RowRefShape {
  readonly table: string;
  readonly key: string;
}

interface FileShape {
  readonly table: string;
  readonly key: string;
}

/** The members of the repositories the handlers call, by their shape. */
interface RowFeatureOrm {
  readonly references?: {
    add(input: { from: RowRefShape; to: RowRefShape; role?: string }): Promise<unknown>;
    remove(input: { from: RowRefShape; to: RowRefShape; role?: string }): Promise<number>;
    of(row: RowRefShape): Promise<unknown>;
    referencedBy(row: RowRefShape, options?: { readonly limit?: number }): Promise<unknown>;
  };
  readonly attachments?: {
    begin(input: Record<string, unknown>, options: { bucket: Bucket | ContentBucket }): Promise<unknown>;
    complete(file: { table: string; id: string }, options: { bucket: Bucket | ContentBucket }): Promise<unknown>;
    list(row: RowRefShape): Promise<unknown>;
    get(file: { table: string; id: string }): Promise<FileShape>;
    download(file: { table: string; id: string }, options: { bucket: Bucket | ContentBucket; variant?: string }): Promise<unknown>;
    caption(file: { table: string; id: string; caption: string | null }): Promise<unknown>;
    detach(file: { table: string; id: string }): Promise<void>;
    file(input: Record<string, unknown>): Promise<unknown>;
  };
}

/** The key the repositories hold the read of a row's mentions under (orm.ts), whichever copy of the runtime opened them. */
const ORM_MENTIONS = Symbol.for('superschematic.orm.mentions');

/** The key they hold the read of their caller's access to a row under (orm.ts). */
const ORM_ACCESS = Symbol.for('superschematic.orm.access');

/**
 * What the caller of orm, repositories opened for one (calledOrm), may do
 * with type's row key (#1400): the last of the table's levels it holds, and
 * whether it may change whom the row is shared with. caller is whose
 * permissions the @audience's sharePermission is asked of. A row it does not
 * see is the repositories' NotFoundError. No package entry exports it.
 *
 * @internal
 */
export async function rowAccess(orm: object, caller: BehaviorCaller, type: string, key: string): Promise<{ readonly level: string; readonly shares: boolean }> {
  type Access = (type: string, key: string) => Promise<{ readonly level: string; readonly shares: boolean }>;
  const repositories = (orm as { withBehaviorCaller(caller: BehaviorCaller): { [ORM_ACCESS]?: Access } }).withBehaviorCaller(caller);
  const access = repositories[ORM_ACCESS];
  if (!access) throw new Error(`row feature operation: the repositories read no access, which ${type}'s access runs through`);
  return access.call(repositories, type, key);
}

type Values = Readonly<Record<string, unknown>>;

/** The members of the route's body, an object the input type's parser read; nulls stand for absent members. */
function bodyOf(request: RowFeatureRequest): Values {
  const input = request.input;
  if (input === null || typeof input !== 'object' || Array.isArray(input)) return {};
  return Object.fromEntries(Object.entries(input as Values).filter(([, value]) => value !== null && value !== undefined));
}

/** The row's key as the path holds it, in its wire form. */
function keyOf(operation: RowFeatureOperation, request: RowFeatureRequest): string {
  const key = request.path[operation.key];
  return typeof key === 'bigint' ? key.toString() : String(key ?? '');
}

/** Whether two keys name one row: equal, or one UUID in either of its forms. */
function sameKey(a: string, b: string): boolean {
  if (a === b) return true;
  const x = uuidValue(a);
  return x !== undefined && x === uuidValue(b);
}

/** A row reference of the body's member, a RowRef. */
function rowRefOf(value: unknown): RowRefShape {
  const ref = (value ?? {}) as Values;
  return { table: String(ref.table ?? ''), key: String(ref.key ?? '') };
}

/**
 * Runs a row feature operation of the table's row the path names, through
 * the repositories in orm, within the route's caller, and answers what the
 * references or the attachments answer. bucket is the bucket a file's
 * upload and download sign a URL of; an operation that reads one is the
 * generator's error without it.
 */
export async function rowFeatureOperation(
  orm: object,
  operation: RowFeatureOperation,
  ctx: RequestContext,
  request: RowFeatureRequest,
  bucket?: Bucket | ContentBucket
): Promise<unknown> {
  // The repositories as the route's principal, explicitly, so the reads
  // keep to the caller and the writes record them whichever copy of the
  // runtime the repositories were opened with, as a table operation's do
  // (calledOrm): a principal whose subject is no UUID stamps no write.
  const repositories = calledOrm(orm, ctx.principal ?? null) as RowFeatureOrm;
  const row: RowRefShape = { table: operation.type, key: keyOf(operation, request) };
  const body = bodyOf(request);
  const references = () => {
    if (!repositories.references) throw new Error(`row feature operation: the repositories hold no references, which ${operation.type}'s ${operation.operation} runs through`);
    return repositories.references;
  };
  const attachments = () => {
    if (!repositories.attachments) throw new Error(`row feature operation: the repositories hold no attachments, which ${operation.type}'s ${operation.operation} runs through`);
    return repositories.attachments;
  };
  const files = () => {
    if (!bucket) throw new Error(`row feature operation: ${operation.type}'s ${operation.operation} signs a URL of a bucket, and the router holds none (RouterOptions.attachmentsBucket)`);
    return bucket;
  };
  /** The file the path names, which must be one of the row's. */
  const file = async (): Promise<{ table: string; id: string }> => {
    const ref = { table: operation.type, id: String(request.path.file ?? '') };
    const found = await attachments().get(ref);
    if (!sameKey(found.key, row.key) || found.table !== operation.type) throw notFound(`${operation.type} ${row.key} holds no file ${ref.id}`);
    return ref;
  };
  try {
    switch (operation.operation) {
      case 'references':
        return await references().of(row);
      case 'addReference':
        return await references().add({ from: row, to: rowRefOf(body.to), ...(typeof body.role === 'string' ? { role: body.role } : {}) });
      case 'removeReference':
        return { removed: await references().remove({ from: row, to: rowRefOf(body.to), ...(typeof body.role === 'string' ? { role: body.role } : {}) }) };
      case 'backlinks': {
        const raw = request.query?.limit;
        const limit = typeof raw === 'bigint' ? Number(raw) : typeof raw === 'number' ? raw : undefined;
        return await references().referencedBy(row, limit !== undefined ? { limit } : undefined);
      }
      case 'attachments':
        return await attachments().list(row);
      case 'beginUpload':
        return await attachments().begin({ ...body, to: row }, { bucket: files() });
      case 'completeUpload':
        return await attachments().complete(await file(), { bucket: files() });
      case 'download': {
        const variant = typeof request.query?.variant === 'string' && request.query.variant !== '' ? request.query.variant : undefined;
        return await attachments().download(await file(), { bucket: files(), ...(variant !== undefined ? { variant } : {}) });
      }
      case 'captionAttachment':
        return await attachments().caption({ ...(await file()), caption: typeof body.caption === 'string' ? body.caption : null });
      case 'fileAttachment':
        return await attachments().file({ ...(await file()), to: rowRefOf(body.to), ...(body.move === true ? { move: true } : {}), ...(typeof body.role === 'string' ? { role: body.role } : {}) });
      case 'removeAttachment':
        await attachments().detach(await file());
        return true;
      case 'mentions': {
        const mentions = (repositories as { [ORM_MENTIONS]?: (type: string, key: string) => Promise<unknown> })[ORM_MENTIONS];
        if (!mentions) throw new Error(`row feature operation: the repositories read no mentions, which ${operation.type}'s mentions runs through`);
        return await mentions.call(repositories, operation.type, row.key);
      }
      case 'access':
        return await rowAccess(repositories, behaviorCaller(ctx), operation.type, row.key);
    }
  } catch (error) {
    throw problemOf(operation, error);
  }
  throw internal(`row feature operation: ${String(operation.operation)} is no operation of a table's references and files`);
}

/** The problem an error of the references or the attachments is. */
function problemOf(operation: RowFeatureOperation, error: unknown): unknown {
  if (error instanceof HttpProblem) return error;
  if (error === null || typeof error !== 'object') return error;
  const { name, code, message, details } = error as { name?: unknown; code?: unknown; message?: unknown; details?: unknown };
  if (name === 'NotFoundError') return notFound(typeof message === 'string' && message !== '' ? message : `${operation.type} not found`, { cause: error });
  // A row its caller reads and may not change so, with the level it lacks (#1324).
  if (name === 'AccessRefusedError') {
    const { needs } = error as { needs?: unknown };
    return forbidden(typeof message === 'string' ? message : undefined, { cause: error, ...(typeof needs === 'string' ? { details: { needs } } : {}) });
  }
  if (name === 'RowFeatureError' && typeof code === 'string') {
    const status = code === 'attachment_processing' ? 409 : 422;
    return new HttpProblem(status, typeof message === 'string' ? message : code, {
      code,
      ...(details !== null && typeof details === 'object' && Object.keys(details).length > 0 ? { details } : {}),
      cause: error,
    });
  }
  return error;
}
