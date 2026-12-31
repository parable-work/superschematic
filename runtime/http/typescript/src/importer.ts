import { hasAnyPermission, intersectPermissions, type PermissionMatcher, type Principal } from './auth.js';
import { DATABASE_ENDED } from './batch-routes.js';
import { ObjectNotFoundError, type Bucket } from './bucket.js';
import { withCaller } from './caller.js';
import { envelopeResponse } from './envelope.js';
import { IDEMPOTENCY_KEY_HEADER, IdempotencyCode, isIdempotencyKey } from './idempotency.js';
import { ImportFileError, ImportFileReader, ImportParts, importFormatOf, importPartOf, type ImportRecord } from './import-file.js';
import { hasRestrictions, ormRestrictionReader } from './moderation.js';
import { multipartBoundary, streamMultipart } from './multipart.js';
import type { OperationSpec, RequestContext } from './operation.js';
import { ormDialect } from './orm.js';
import { HttpProblem, badRequest, forbidden, payloadTooLarge, problemBody } from './problem.js';
import type { QueueDefinition } from './queue-core.js';
import { enqueue, type QueueQueryable } from './queue-orm.js';
import { Sha256 } from './sha256.js';
import { databaseError } from './database-error.js';
import { tableCreate, tableRead, tableUpdate, type TableOperation } from './table-routes.js';
import { withStanding } from './people.js';
import { hasTeamMembers, teamsOf } from './teams.js';
import { NoTenantError, currentTenant, withSystemBypass } from './tenancy.js';
import { BODY_NOT_MULTIPART, DATA_PART, mediaTypeOf, parseUploadFields } from './upload.js';
import { base62UUID, uuidToDb, uuidValue } from './uuid.js';

/*
A declared importer (#820): the start and cancel routes of an @importer
class, and the worker of its queue.

A start reads its multipart body as it arrives. The file's records are kept
in the bucket a part at a time (import-file.ts), and once the file is whole
one transaction marks the import queued and writes the first part's message.
A file that is refused, for its form, its columns or its size, leaves
nothing. A start under an Idempotency-Key keeps the key on the import: a
repeat of it by the same person, with the same file and options, answers
the import the first one started, and starts none.

The worker settles a part's lines in order, each in a transaction of its own
that also records the line's result and moves the import past it. So a line
is settled once, however often its message is delivered, and two deliveries
at once settle different lines. A line runs as the person who started the
import, with what they may do when it runs, narrowed to what they held when
they started it: personOf looks them up before each line, and an import of a
person who is gone, disabled or no longer allowed fails, and says why.

A line finds its row by the importer's key, read as the person. A row it
finds is changed by the table's update, or left as it is; for a key it finds
no row under it runs the table's create, whose own conflict is what a line
gets that names a row the person may not read. Each is the handler its route
would run (table-routes.ts), so a line is held to all a request is held to
and leaves the events a request leaves. A line that is refused is recorded
with the status, the code and the field errors its request would have been
answered, less any words that repeat the line's own values, and the lines
after it go on. Any other failure is no line's: the message fails and is
tried again, and an import whose message is out of tries fails.
*/

/** The statements of one dialect (internal/generator/importplan, which says what each takes). */
export type ImportStatements = Readonly<
  Record<
    | 'begin' | 'repeat' | 'upload' | 'queue' | 'discard' | 'load' | 'lock' | 'run' | 'line' | 'settle' | 'nextPart'
    | 'finish' | 'fail' | 'cancel' | 'kept' | 'stalled' | 'ended' | 'forget' | 'prune',
    string
  >
>;

/** A member a file may set. */
export interface ImportField {
  readonly name: string;
  readonly kind: string;
  readonly nullable?: boolean;
  readonly default?: boolean;
  readonly createOnly?: boolean;
}

/** What an importer takes (importplan.Importer). */
export interface ImporterPlan {
  readonly name: string;
  readonly type: string;
  readonly bucket: string;
  readonly permissions: readonly string[];
  readonly readPermission?: string;
  readonly key: readonly string[];
  readonly fields: readonly ImportField[];
  readonly maxBytes: number;
  readonly maxLines: number;
  readonly maxLineBytes: number;
  readonly retentionSeconds: number;
}

/** The plan of an API's importers, as importplan writes it. */
export interface ImportPlan {
  readonly tenant: boolean;
  readonly postgres?: ImportStatements;
  readonly sqlite?: ImportStatements;
  readonly importers: readonly ImporterPlan[];
}

/** What a body of an importer's row is parsed by: a generated type's parser. */
export type ImportParse = (value: unknown) => unknown;

/** An importer's operations: the read its routes answer with, and those its worker runs for a line, which no route serves. */
export interface ImporterOperations {
  readonly get: TableOperation;
  readonly read: TableOperation;
  readonly create: TableOperation;
  readonly update?: TableOperation;
  readonly parseKey: ImportParse;
  readonly parseCreate: ImportParse;
  readonly parseUpdate?: ImportParse;
}

/** Who started an import, as its run records them. */
export interface ImportCaller {
  readonly subject: string;
  readonly permissions: readonly string[];
  /** The API key the import was started with. */
  readonly apiKeyId?: string;
}

/** Why an import stops: the person it acts as may not go on, or its worker cannot. */
export class ImportStop extends Error {
  constructor(
    readonly code: string,
    readonly detail: string
  ) {
    super(detail);
    this.name = 'ImportStop';
  }
}

/**
 * The person an import acts as, as they are now: their principal, with the
 * permissions they hold now. null for one who cannot be looked up, whose
 * start is refused; an ImportStop, thrown, for one who may no longer act.
 * The import runs with no more than both this and its start allowed.
 */
export type ImportPersonOf = (caller: ImportCaller) => Promise<Principal | null>;

export interface ImportsOptions {
  readonly plan: ImportPlan;
  readonly operations: Readonly<Record<string, ImporterOperations>>;
  /** The @queue() @imports("work") queue. */
  readonly queue: QueueDefinition<any, any>;
  /** The generated ORM of the API's database. */
  readonly orm: object;
  /** The buckets the importers name, by their service. */
  readonly buckets: Readonly<Record<string, Bucket>>;
  /** Looks the person up. Without it no import starts. */
  readonly personOf?: ImportPersonOf;
  /** The router's own, when it has them (RouterRuntimeOptions). */
  readonly permissionMatcher?: PermissionMatcher;
  readonly behaviorPermissions?: readonly string[];
}

/**
 * How a server looks an import's person up: the implementation's
 * importPerson export, when it has one, made with deps, and fallback
 * otherwise (identityImportPerson for an API that signs its users in with
 * the identity runtime).
 */
export async function importPersonOf<D>(implementation: object, deps: D, fallback?: ImportPersonOf): Promise<ImportPersonOf | undefined> {
  const own = (implementation as { importPerson?: unknown }).importPerson;
  if (own === undefined) return fallback;
  if (typeof own !== 'function') throw new Error('the implementation exports importPerson, which is no function (deps) => (caller) => principal');
  const made: unknown = await (own as (deps: D) => unknown)(deps);
  if (typeof made !== 'function') throw new Error("the implementation's importPerson(deps) answered no function (caller) => principal");
  return made as ImportPersonOf;
}

interface Tx extends QueueQueryable {
  query(config: { text: string; values: unknown[] }): Promise<{ rows: unknown[]; rowCount: number | null }>;
  exec(text: string, values?: readonly unknown[]): Promise<number>;
  transaction<T>(fn: (tx: Tx) => Promise<T>): Promise<T>;
}

/** An import as its statements read it. */
interface Run {
  readonly id: string;
  readonly importer: string;
  readonly state: string;
  readonly existing: string;
  readonly dryRun: boolean;
  readonly columns: Readonly<Record<string, string>> | null;
  readonly startedBy: string;
  readonly caller: ImportCaller;
  readonly partCount: number;
  readonly nextPart: number;
  readonly nextLine: number;
  readonly filesKept: boolean;
  readonly requestDigest: string | null;
}

type Outcome = 'created' | 'updated' | 'skipped' | 'refused';

interface FieldErrors {
  [path: string]: { validator: string; message: string }[];
}

/** What came of a line. */
interface Result {
  readonly outcome: Outcome;
  readonly rowId?: string;
  readonly status?: number;
  readonly code?: string;
  readonly detail?: string;
  readonly errors?: FieldErrors;
}

/** What a start asks for beside its file. */
interface Asked {
  readonly columns: Readonly<Record<string, string>>;
  readonly existing: string;
  readonly dryRun: boolean;
}

const MAX_DATA_BYTES = 1 << 20;
/** What a start's body may hold beside its file and its data part. */
const MAX_FRAMING_BYTES = 1 << 20;
const MAX_ATTEMPTS = 5;
/** How long an import may stand still before a sweep ends it. */
const STALLED_SECONDS = 24 * 60 * 60;
const REFUSED = 'The line does not match the declared input';

/** Rolls a dry run's savepoint back once the line has run. */
class Tried extends Error {
  constructor(readonly result: Result) {
    super('dry run');
  }
}

/** The import was cancelled, or ended, between two lines. */
class Ended extends Error {}

/** An API's importers: what its router's start and cancel routes run, and its worker's handler. */
export interface Imports {
  /** Starts an import of the importer named: the route's whole answer. */
  start(name: string, ctx: RequestContext): Promise<Response>;
  /** Stops the import whose id the path names, and answers it. */
  cancel(name: string, ctx: RequestContext, id: string): Promise<unknown>;
  /** Settles the lines of a part. last says the queue tries the message no more. */
  handle(message: { readonly importId: string; readonly part: number }, signal?: AbortSignal, last?: boolean): Promise<void>;
  /** Ends imports that stand still, deletes the parts of the ones that ended, and prunes those past their retention. */
  prune(limit: number): Promise<number>;
}

export function createImports(options: ImportsOptions): Imports {
  return new ApiImports(options);
}

class ApiImports implements Imports {
  private readonly statements: ImportStatements;
  private readonly orm: Tx;

  constructor(private readonly options: ImportsOptions) {
    const dialect = ormDialect(options.orm);
    const statements = options.plan[dialect];
    if (!statements) throw new Error(`imports: the plan holds no statements for ${dialect}; add the dialect to the DB service's outputs.sql.dialects`);
    this.statements = statements;
    this.orm = options.orm as Tx;
    for (const importer of options.plan.importers) {
      if (!options.operations[importer.name]) throw new Error(`imports: ${importer.name} has no operations`);
      if (!options.buckets[importer.bucket]) throw new Error(`imports: ${importer.name} keeps its files in the bucket ${importer.bucket}, which is not open`);
    }
  }

  private importer(name: string): { readonly plan: ImporterPlan; readonly operations: ImporterOperations; readonly bucket: Bucket } {
    const plan = this.options.plan.importers.find(importer => importer.name === name);
    if (!plan) throw new Error(`imports: this API has no importer ${name}; another API's import is on its queue`);
    return { plan, operations: this.options.operations[name]!, bucket: this.options.buckets[plan.bucket]! };
  }

  /** The values of a statement, the tenant's key after them on a tenant's tables. */
  private values(values: readonly unknown[]): unknown[] {
    if (!this.options.plan.tenant) return [...values];
    const tenant = currentTenant();
    if (!tenant) throw new NoTenantError('imports: the import tables are tenant-scoped and need an active TenantContext');
    return [...values, uuidValue(tenant.tenantId) === undefined ? tenant.tenantId : uuidToDb(tenant.tenantId)];
  }

  private exec(tx: Tx, statement: keyof ImportStatements, ...values: unknown[]): Promise<number> {
    return tx.exec(this.statements[statement], this.values(values));
  }

  private async read(tx: Tx, statement: 'repeat' | 'load' | 'lock', ...values: unknown[]): Promise<Run | undefined> {
    return (await rowsOf<Run>(tx, this.statements[statement], this.values(values)))[0];
  }

  private view(name: string, ctx: RequestContext, id: string): Promise<unknown> {
    return tableRead(this.options.orm, this.importer(name).operations.get, ctx, { path: { id }, query: {} });
  }

  // Starting.

  async start(name: string, ctx: RequestContext): Promise<Response> {
    const { plan, bucket } = this.importer(name);
    const caller = await this.starter(plan, ctx.principal);
    const key = ctx.headers.get(IDEMPOTENCY_KEY_HEADER);
    if (key !== null && !isIdempotencyKey(key)) {
      throw new HttpProblem(400, `${IDEMPOTENCY_KEY_HEADER} is 1 to 255 printable ASCII characters`, { code: IdempotencyCode.INVALID });
    }
    const contentType = ctx.headers.get('content-type') ?? '';
    if (mediaTypeOf(contentType) !== 'multipart/form-data' || !ctx.raw.body) throw badRequest(BODY_NOT_MULTIPART);

    const id = crypto.randomUUID();
    const begun = await this.orm.transaction(tx => this.exec(tx, 'begin', id, name, 'update', 0, '', caller.subject, JSON.stringify(caller), key));
    if (begun === 0) return this.repeat(name, ctx, caller, key!);

    let kept = 0;
    try {
      const sent = await this.receive(plan, ctx, async part => {
        // The count is written before the part, so a sweep finds every one.
        if ((await this.orm.transaction(tx => this.exec(tx, 'upload', kept + 1, id))) !== 1) throw interrupted();
        await bucket.put(partName(id, kept), part, { contentType: 'application/x-ndjson' });
        kept++;
      });
      await this.orm.transaction(async tx => {
        const queued = await this.exec(
          tx, 'queue', sent.fileName, sent.asked.existing, sent.asked.dryRun ? 1 : 0, JSON.stringify(sent.columns), JSON.stringify(sent.ignored), sent.lines, sent.digest, id
        );
        if (queued !== 1) throw interrupted();
        await enqueue(tx, this.options.queue, { importId: wireId(id), part: 0 });
      });
    } catch (error) {
      await this.discard(bucket, id, kept + 1).catch(() => undefined);
      throw error;
    }
    return envelopeResponse(await this.view(name, ctx, wireId(id)), ctx.requestId);
  }

  /**
   * Who an import started by principal acts as: a user, by their session or
   * their API key, whom personOf finds and who may start one. A service, a
   * party, an agent run, and a user another acts for or an app they granted
   * calls as, are refused: the worker could not say later what they may do.
   */
  private async starter(plan: ImporterPlan, principal: Principal | null): Promise<ImportCaller> {
    const refused = (): HttpProblem => forbidden('An import is started by a person, signed in or with their API key', { code: 'import_caller' });
    if (!principal || principal.subject === '' || (principal.kind ?? 'user') !== 'user' || principal.actingFor) throw refused();
    if (principal.credential && principal.credential.kind !== 'apiKey') throw refused();
    const caller: ImportCaller = {
      subject: principal.subject,
      permissions: [...principal.permissions],
      ...(principal.credential ? { apiKeyId: principal.credential.id } : {}),
    };
    try {
      await this.person(plan, caller);
    } catch (error) {
      if (error instanceof ImportStop) throw refused();
      throw error;
    }
    return caller;
  }

  /** The person caller names as they are now, and may be: an ImportStop for one who may not go on. */
  private async person(plan: ImporterPlan, caller: ImportCaller): Promise<Principal> {
    const now = await this.options.personOf?.(caller);
    if (!now) throw new ImportStop('person_unknown', 'The person who started the import cannot be looked up');
    const { orm, permissionMatcher } = this.options;
    const teams = now.teams ?? (hasTeamMembers(orm) ? await teamsOf(orm, [caller.subject]) : undefined);
    const { teams: _teams, ...rest } = now;
    const person = await withStanding(orm, {
      ...rest,
      subject: caller.subject,
      kind: 'user',
      permissions: intersectPermissions(caller.permissions, now.permissions),
      ...(teams && teams.length > 0 ? { teams } : {}),
    });
    if (plan.permissions.length > 0 && !(permissionMatcher ?? hasAnyPermission)(person.permissions, plan.permissions)) {
      throw new ImportStop('permission_lost', 'The person who started the import may no longer import');
    }
    if (hasRestrictions(orm) && (await ormRestrictionReader(orm)([caller.subject], '', new Date()))) {
      throw new ImportStop('person_restricted', 'The person who started the import is under a restriction');
    }
    return person;
  }

  /** Answers a start whose key the person has used: the import it started. */
  private async repeat(name: string, ctx: RequestContext, caller: ImportCaller, key: string): Promise<Response> {
    const { plan } = this.importer(name);
    const first = await this.orm.transaction(tx => this.read(tx, 'repeat', name, caller.subject, key));
    if (!first || first.state === 'uploading') {
      throw new HttpProblem(409, `The first request under this ${IDEMPOTENCY_KEY_HEADER} is still running`, {
        code: IdempotencyCode.IN_FLIGHT, details: { retryAfterSeconds: 5 }, headers: { 'retry-after': '5' },
      });
    }
    const sent = await this.receive(plan, ctx, async () => undefined);
    if (sent.digest !== first.requestDigest) {
      throw new HttpProblem(422, `This ${IDEMPOTENCY_KEY_HEADER} was used for another request`, { code: IdempotencyCode.REUSED });
    }
    return envelopeResponse(await this.view(name, ctx, wireId(first.id)), ctx.requestId, 200, { 'idempotent-replay': 'true' });
  }

  /** Reads a start's body, handing each part of its file to keep. */
  private async receive(plan: ImporterPlan, ctx: RequestContext, keep: (part: Uint8Array) => Promise<void>) {
    const hash = new Sha256();
    let asked: Asked | undefined;
    let file: { readonly name: string; readonly reader: ImportFileReader } | undefined;
    let boundary: string;
    try {
      boundary = multipartBoundary(ctx.headers.get('content-type')!);
    } catch (error) {
      throw badRequest(BODY_NOT_MULTIPART, { cause: error });
    }
    const spec = ctx.operation;
    const member = spec.uploads![0]!.name;
    try {
      for await (const part of streamMultipart(chunksOf(ctx.raw.body!, plan.maxBytes + MAX_DATA_BYTES + MAX_FRAMING_BYTES), boundary)) {
        if (part.name === DATA_PART && part.filename === undefined && !asked) {
          asked = askedOf(spec, await textOf(part.body));
        } else if (part.name === member && part.filename !== undefined && !file) {
          const format = importFormatOf(part.filename);
          if (!format) throw new ImportFileError('uploadExtension', `file name does not end in ${spec.uploads![0]!.extensions.join(', ')}`);
          file = { name: part.filename, reader: new ImportFileReader(format, plan) };
          const parts = new ImportParts();
          const take = async (records: Iterable<ImportRecord>): Promise<void> => {
            for (const record of records) {
              const full = parts.add(record, file!.reader.format === 'csv' ? file!.reader.columns : []);
              if (full) await keep(full);
            }
          };
          for await (const chunk of part.body) {
            hash.update(chunk);
            await take(file.reader.read(chunk));
          }
          await take(file.reader.close());
          const rest = parts.take();
          if (rest) await keep(rest);
        }
      }
    } catch (error) {
      if (error instanceof ImportFileError) throw refusedInput({ [member]: [{ validator: error.validator, message: error.message }] });
      if (error instanceof Error && error.name === 'MultipartError') throw badRequest(BODY_NOT_MULTIPART, { cause: error });
      throw error;
    }
    if (!file) throw refusedInput({ [member]: [{ validator: 'required', message: 'required file' }] });
    asked ??= askedOf(spec, '');
    const { columns, ignored } = columnsOf(plan, file.reader, asked);
    hash.update(new TextEncoder().encode(`\n${asked.existing}\n${asked.dryRun}\n${Object.keys(asked.columns).sort().map(name => JSON.stringify([name, asked!.columns[name]])).join('\n')}`));
    return { fileName: file.name, asked, columns, ignored, lines: file.reader.lines, digest: hex(hash.digest()) };
  }

  private async discard(bucket: Bucket, id: string, parts: number): Promise<void> {
    // An import that was queued, though its commit's answer was lost, keeps
    // its file.
    const run = await this.orm.transaction(tx => this.read(tx, 'lock', id));
    if (run?.state !== 'uploading') return;
    await deleteParts(bucket, id, parts);
    await this.orm.transaction(tx => this.exec(tx, 'discard', id));
  }

  async cancel(name: string, ctx: RequestContext, id: string): Promise<unknown> {
    // Who may read it may cancel it, and for anyone else it is not there.
    await this.view(name, ctx, id);
    await this.orm.transaction(tx => this.exec(tx, 'cancel', uuidToDb(id), name));
    return this.view(name, ctx, id);
  }

  // Settling.

  async handle(message: { readonly importId: string; readonly part: number }, signal?: AbortSignal, last = false): Promise<void> {
    const id = uuidToDb(message.importId);
    const run = await this.orm.transaction(async tx => {
      await this.exec(tx, 'run', id);
      return this.read(tx, 'load', id);
    });
    // A run the retention took, and a part another delivery settled.
    if (!run || (run.state === 'running' && run.nextPart !== message.part)) return;
    const { bucket } = this.importer(run.importer);
    let line = 0;
    try {
      if (run.state === 'running') await this.settlePart(run, message.part, signal, n => (line = n));
    } catch (error) {
      if (error instanceof ImportStop) {
        await this.orm.transaction(tx => this.exec(tx, 'fail', error.code, error.detail, id));
      } else if (signal?.aborted) {
        throw error;
      } else if (!(error instanceof Ended)) {
        const at = line > 0 ? `line ${line}` : `part ${message.part}`;
        if (last) await this.orm.transaction(tx => this.exec(tx, 'fail', 'failed', `The import stopped at ${at}, which could not be settled`, id));
        // The database's own words may repeat a value of the line.
        throw new Error(`import ${id}: ${at} could not be settled: ${kindOfError(error)}`);
      }
    }
    const after = await this.orm.transaction(tx => this.read(tx, 'load', id));
    if (after && after.filesKept && !['uploading', 'queued', 'running'].includes(after.state)) {
      await deleteParts(bucket, id, after.partCount);
      await this.orm.transaction(tx => this.exec(tx, 'kept', id));
    }
  }

  private async settlePart(run: Run, part: number, signal: AbortSignal | undefined, at: (line: number) => void): Promise<void> {
    const { plan, operations, bucket } = this.importer(run.importer);
    if (part < run.partCount) {
      const held = await bucket.get(partName(run.id, part));
      const { header, records } = importPartOf(await new Response(held.body as BodyInit).text());
      for (const record of records) {
        if (record.n < run.nextLine) continue;
        if (signal?.aborted) throw new Error('the worker is stopping');
        at(record.n);
        // Looked up outside the line's transaction, as a request's caller is.
        const person = await this.person(plan, run.caller);
        await this.settleLine(run, plan, operations, header, record, person, signal);
      }
      at(0);
    }
    await this.orm.transaction(async tx => {
      if ((await this.exec(tx, 'nextPart', part + 1, run.id, part)) !== 1) return;
      if (part + 1 < run.partCount) await enqueue(tx, this.options.queue, { importId: wireId(run.id), part: part + 1 });
      else await this.exec(tx, 'finish', run.id);
    });
  }

  private async settleLine(run: Run, plan: ImporterPlan, operations: ImporterOperations, header: readonly string[], record: ImportRecord, person: Principal, signal?: AbortSignal): Promise<void> {
    for (let attempt = 1; ; attempt++) {
      try {
        await this.orm.transaction(async tx => {
          const now = await this.read(tx, 'lock', run.id);
          if (now?.state !== 'running') throw new Ended();
          if (now.nextLine > record.n) return;
          const result = await this.tried(tx, run, plan, operations, header, record, person, signal);
          const count = (outcome: Outcome): number => (result.outcome === outcome ? 1 : 0);
          await this.exec(
            tx, 'line', crypto.randomUUID(), run.id, run.importer, run.startedBy, record.n, result.outcome, result.rowId ?? null, result.status ?? null,
            result.code ?? null, result.detail ?? null, result.errors ? JSON.stringify(result.errors) : null
          );
          await this.exec(tx, 'settle', record.n + 1, count('created'), count('updated'), count('skipped'), count('refused'), run.id);
        });
        return;
      } catch (error) {
        if (!DATABASE_ENDED.has(databaseError(error)?.code ?? '') || attempt === MAX_ATTEMPTS) throw error;
        await new Promise(resolve => setTimeout(resolve, Math.random() * 25 * 2 ** attempt));
      }
    }
  }

  /** What comes of a line, whose writes a dry run takes back. */
  private async tried(tx: Tx, run: Run, plan: ImporterPlan, operations: ImporterOperations, header: readonly string[], record: ImportRecord, person: Principal, signal?: AbortSignal): Promise<Result> {
    if (record.e !== undefined) return { outcome: 'refused', status: 400, code: 'invalid_line', detail: record.e };
    const line = lineOf(plan, run.columns ?? {}, header, record);
    const settle = (on: Tx): Promise<Result> =>
      withCaller(person, async () => {
        try {
          return await this.write(on, run, plan, operations, line, person, signal);
        } catch (error) {
          return refusalOf(error, line);
        }
      });
    if (!run.dryRun) return settle(tx);
    try {
      return await tx.transaction(async on => {
        throw new Tried(await settle(on));
      });
    } catch (error) {
      if (error instanceof Tried) {
        // The row a line would have made is gone with its savepoint.
        const { rowId, ...rest } = error.result;
        return rest.outcome === 'created' || rowId === undefined ? rest : error.result;
      }
      throw error;
    }
  }

  private async write(tx: Tx, run: Run, plan: ImporterPlan, operations: ImporterOperations, line: Line, person: Principal, signal?: AbortSignal): Promise<Result> {
    const ctx = this.lineContext(run.id, person, signal);
    if (Object.keys(line.errors).length > 0) throw refusedInput(line.errors);
    const missing = plan.key.filter(name => line.values[name] === undefined || line.values[name] === null);
    if (missing.length > 0) throw refusedInput(required(missing));
    const key = parsed(operations.parseKey, pick(line.values, plan.key)) as Record<string, unknown>;
    const [first, ...rest] = plan.key;
    const find: TableOperation = { ...operations.read, key: first!, fixed: Object.fromEntries(rest.map(name => [name, key[name]])) };
    for (let again = false; ; again = true) {
      const row = await tableRead(tx, find, ctx, { path: { [first!]: key[first!] }, query: {} }).catch((error: unknown) => {
        if (error instanceof HttpProblem && error.status === 404) return undefined;
        throw error;
      });
      try {
        if (row === undefined) {
          const blank = plan.fields.filter(field => !field.default && line.values[field.name] === undefined && !plan.key.includes(field.name)).map(field => field.name);
          if (blank.length > 0) throw refusedInput(required(blank));
          const made = await tableCreate(tx, operations.create, ctx, { path: {}, query: {}, input: parsed(operations.parseCreate, line.values) });
          return { outcome: 'created', rowId: keyOf(operations.create, made) };
        }
        const rowId = keyOf(operations.read, row);
        if (run.existing === 'skip') return { outcome: 'skipped', rowId };
        const changes = plan.fields.filter(field => !plan.key.includes(field.name) && !field.createOnly);
        // An empty cell cannot empty a column that is never null: leaving it
        // out would answer that a change was made.
        const blank = changes.filter(field => line.blank.has(field.name)).map(field => field.name);
        if (blank.length > 0) throw refusedInput(required(blank));
        const kept = plan.fields.filter(field => field.createOnly && !plan.key.includes(field.name) && line.values[field.name] !== undefined).map(field => field.name);
        const detail = kept.length > 0 ? { detail: `${kept.join(', ')} is set on a new row only, and was left as it is` } : {};
        const values = pick(line.values, changes.map(field => field.name));
        if (Object.keys(values).length === 0 || !operations.update) return { outcome: 'skipped', rowId, ...detail };
        const path = { [operations.update.key!]: (row as Record<string, unknown>)[operations.read.key!] };
        await tableUpdate(tx, operations.update, ctx, { path, query: {}, input: parsed(operations.parseUpdate!, values) });
        return { outcome: 'updated', rowId, ...detail };
      } catch (error) {
        // Another import, or a person, wrote the row meanwhile: it is read
        // once more, and a conflict that stays is the line's.
        if (again || !(error instanceof HttpProblem) || (error.status !== 409 && !(error.status === 404 && row !== undefined))) throw error;
      }
    }
  }

  /** The context a line's operations run in: a request of the person's that no route received. */
  private lineContext(id: string, principal: Principal, signal: AbortSignal | undefined): RequestContext {
    const { permissionMatcher, behaviorPermissions } = this.options;
    const raw = new Request('http://import.invalid/', { method: 'POST' });
    return {
      requestId: id,
      operation: { name: 'import', method: 'POST', path: '/' } as unknown as OperationSpec,
      method: 'POST',
      path: '/',
      headers: raw.headers,
      raw,
      signal: signal ?? new AbortController().signal,
      pathParams: {},
      query: new URLSearchParams(),
      principal,
      serviceCaller: null,
      ...(permissionMatcher ? { permissionMatcher } : {}),
      ...(behaviorPermissions ? { behaviorPermissions } : {}),
      responseHeaders: new Headers(),
    };
  }

  async prune(limit: number): Promise<number> {
    const sweep = <T>(fn: (tx: Tx) => Promise<T>): Promise<T> => withSystemBypass(() => this.orm.transaction(fn));
    await sweep(tx => tx.exec(this.statements.stalled, ['stalled', 'The import stood still for a day', STALLED_SECONDS]));
    const ended = await sweep(tx => rowsOf<{ id: string; importer: string; partCount: number }>(tx, this.statements.ended, [limit]));
    for (const run of ended) {
      const importer = this.options.plan.importers.find(candidate => candidate.name === run.importer);
      if (!importer) continue;
      await deleteParts(this.options.buckets[importer.bucket]!, run.id, run.partCount);
      await sweep(tx => tx.exec(this.statements.forget, [run.id]));
    }
    let pruned = 0;
    for (const importer of this.options.plan.importers) {
      pruned += await sweep(tx => tx.exec(this.statements.prune, [importer.name, importer.retentionSeconds, limit]));
    }
    return pruned;
  }
}

/** The rows of a statement that answers one column of JSON text. */
async function rowsOf<T>(tx: Tx, text: string, values: unknown[]): Promise<T[]> {
  const { rows } = await tx.query({ text, values });
  return rows.map(row => {
    const value = Object.values(row as Record<string, unknown>)[0];
    return (typeof value === 'string' ? JSON.parse(value) : value) as T;
  });
}

function wireId(id: string): string {
  const value = uuidValue(id);
  return value === undefined ? id : base62UUID(value);
}

function partName(id: string, part: number): string {
  return `imports/${id}/${part}`;
}

async function deleteParts(bucket: Bucket, id: string, parts: number): Promise<void> {
  for (let part = 0; part < parts; part++) {
    try {
      await bucket.delete(partName(id, part));
    } catch (error) {
      if (!(error instanceof ObjectNotFoundError)) throw error;
    }
  }
}

function hex(bytes: Uint8Array): string {
  return Array.from(bytes, byte => byte.toString(16).padStart(2, '0')).join('');
}

function interrupted(): HttpProblem {
  return new HttpProblem(503, 'The import was ended while its file was read; send it again', { code: 'import_interrupted' });
}

/** A body as it arrives, refused past limit bytes. */
async function* chunksOf(body: ReadableStream<Uint8Array>, limit: number): AsyncGenerator<Uint8Array> {
  const reader = body.getReader();
  let done = false;
  let bytes = 0;
  try {
    for (;;) {
      const step = await reader.read();
      if (step.done) {
        done = true;
        return;
      }
      bytes += step.value.length;
      if (bytes > limit) throw payloadTooLarge();
      yield step.value;
    }
  } finally {
    if (!done) await reader.cancel().catch(() => undefined);
  }
}

async function textOf(body: AsyncIterable<Uint8Array>): Promise<string> {
  const decoder = new TextDecoder();
  let text = '';
  let bytes = 0;
  for await (const chunk of body) {
    bytes += chunk.length;
    if (bytes > MAX_DATA_BYTES) throw badRequest(`The ${DATA_PART} part is over the ${MAX_DATA_BYTES} bytes allowed`);
    text += decoder.decode(chunk, { stream: true });
  }
  return text + decoder.decode();
}

/** What the data part asks for. */
function askedOf(spec: OperationSpec, text: string): Asked {
  let value: unknown = {};
  if (text !== '') {
    try {
      value = JSON.parse(text);
    } catch (error) {
      throw badRequest('Request body is not valid JSON', { cause: error });
    }
  }
  const input = parsed(fields => parseUploadFields(spec, fields), value) as { columns?: Record<string, string | null> | null; existing?: string | null; dryRun?: boolean | null };
  // A column named as null sets no field, as one named as "" does.
  const columns = Object.fromEntries(Object.entries(input.columns ?? {}).map(([column, field]) => [column, field ?? '']));
  return { columns, existing: input.existing ?? 'update', dryRun: input.dryRun ?? false };
}

/** The field each column of the file sets, and the columns that set none. */
function columnsOf(plan: ImporterPlan, file: ImportFileReader, asked: Asked): { columns: Record<string, string>; ignored: string[] } {
  const errors: FieldErrors = {};
  const refuse = (message: string): void => {
    (errors.columns ??= []).push({ validator: 'importColumns', message });
  };
  const fields = new Set(plan.fields.map(field => field.name));
  // An NDJSON file with no rows names no column, and there is none to miss.
  const empty = file.format === 'ndjson' && file.lines === 0;
  for (const [column, field] of Object.entries(asked.columns)) {
    if (!empty && !file.columns.includes(column)) refuse(`the file has no column ${JSON.stringify(column)}`);
    if (field !== '' && !fields.has(field)) refuse(`${JSON.stringify(field)} is no field a file sets: ${[...fields].join(', ')}`);
  }
  const columns: Record<string, string> = {};
  const ignored: string[] = [];
  const setBy = new Map<string, string>();
  for (const column of file.columns) {
    const field = Object.hasOwn(asked.columns, column) ? asked.columns[column]! : column;
    if (!fields.has(field)) {
      ignored.push(column);
      continue;
    }
    if (setBy.has(field)) refuse(`${JSON.stringify(setBy.get(field))} and ${JSON.stringify(column)} both set ${field}`);
    setBy.set(field, column);
    columns[column] = field;
  }
  for (const name of plan.key) if (!empty && !setBy.has(name)) refuse(`no column of the file sets ${name}, which a line's row is found by`);
  if (errors.columns) throw refusedInput(errors);
  return { columns, ignored };
}

/** A line's values by field, the fields it gives nothing for though they are never null, and those it gives what they cannot hold. */
interface Line {
  readonly values: Record<string, unknown>;
  readonly blank: Set<string>;
  readonly errors: FieldErrors;
  /** The line's own words, which no result repeats. */
  readonly words: readonly string[];
}

const NUMBER = /^[+-]?(\d+(\.\d*)?|\.\d+)([eE][+-]?\d+)?$/u;

function lineOf(plan: ImporterPlan, columns: Readonly<Record<string, string>>, header: readonly string[], record: ImportRecord): Line {
  const values: Record<string, unknown> = {};
  const blank = new Set<string>();
  const errors: FieldErrors = {};
  const words: string[] = [];
  const given: [string, unknown][] = record.c ? record.c.map((cell, i): [string, unknown] => [header[i]!, cell]) : Object.entries(record.o ?? {});
  for (const [column, raw] of given) {
    wordsOf(raw, words);
    const field = Object.hasOwn(columns, column) ? plan.fields.find(candidate => candidate.name === columns[column]) : undefined;
    if (!field) continue;
    let value: unknown = raw;
    if (record.c) {
      const cell = raw as string;
      const text = cell.trim();
      if (cell === '' || (field.kind !== 'text' && text === '')) value = null;
      else if (field.kind === 'number') {
        value = NUMBER.test(text) && Number.isFinite(Number(text)) ? Number(text) : undefined;
        if (value === undefined) errors[field.name] = [{ validator: 'number', message: 'is not a number' }];
      } else if (field.kind === 'boolean') {
        value = { true: true, false: false, '1': true, '0': false }[text.toLowerCase()];
        if (value === undefined) errors[field.name] = [{ validator: 'boolean', message: 'is neither true nor false' }];
      } else if (field.kind === 'json') {
        try {
          value = JSON.parse(text);
        } catch {
          errors[field.name] = [{ validator: 'json', message: 'is not JSON' }];
        }
      }
    }
    if (field.name in errors) continue;
    if (holdsNul(value)) errors[field.name] = [{ validator: 'text', message: 'holds a NUL character' }];
    else if (value === null && !field.nullable) blank.add(field.name);
    else values[field.name] = value;
  }
  return { values, blank, errors, words };
}

function holdsNul(value: unknown): boolean {
  if (typeof value === 'string') return value.includes('\0');
  if (value === null || typeof value !== 'object') return false;
  return Object.entries(value).some(([name, held]) => name.includes('\0') || holdsNul(held));
}

/** Every text and number value holds, as a message would write it. */
function wordsOf(value: unknown, out: string[]): void {
  if (typeof value === 'string') {
    if (value.trim() !== '') out.push(value.trim());
  } else if (typeof value === 'number') {
    out.push(String(value));
  } else if (value !== null && typeof value === 'object') {
    for (const [name, held] of Object.entries(value)) {
      if (!Array.isArray(value)) out.push(name);
      wordsOf(held, out);
    }
  }
}

/** Whether text repeats one of words, apart from the letters and digits around it. */
function repeats(text: string, words: readonly string[]): boolean {
  const within = text.toLowerCase();
  const letter = (char: string | undefined): boolean => char !== undefined && /[\p{L}\p{N}]/u.test(char);
  return words.some(word => {
    const sought = word.toLowerCase();
    for (let at = within.indexOf(sought); at >= 0; at = within.indexOf(sought, at + 1)) {
      if (!letter(within[at - 1]) && !letter(within[at + sought.length])) return true;
    }
    return false;
  });
}

function pick(values: Readonly<Record<string, unknown>>, names: readonly string[]): Record<string, unknown> {
  return Object.fromEntries(names.filter(name => values[name] !== undefined).map(name => [name, values[name]]));
}

function required(names: readonly string[]): FieldErrors {
  return Object.fromEntries(names.map(name => [name, [{ validator: 'required', message: 'required field' }]]));
}

function refusedInput(errors: FieldErrors): HttpProblem {
  return badRequest('Request body does not match the declared input', { details: { location: 'body', reason: 'validation failed' }, extensions: { errors } });
}

/** value as parse reads it, or the 400 of a body it refuses. */
function parsed(parse: ImportParse, value: unknown): unknown {
  let read: unknown;
  try {
    read = parse(value);
  } catch (error) {
    const refused = (typeof error === 'object' && error !== null ? error : {}) as { reason?: unknown; errors?: unknown };
    if (error instanceof HttpProblem || typeof refused.reason !== 'string') throw error;
    throw badRequest('Request body does not match the declared input', {
      cause: error,
      details: { location: 'body', reason: refused.reason },
      extensions: { errors: typeof refused.errors === 'object' && refused.errors !== null ? refused.errors : {} },
    });
  }
  // A scalar's parser reads what it cannot as null, which a member that may
  // be null would keep: the value would be gone without a word.
  const lost = Object.entries(value as Record<string, unknown>).filter(([name, given]) => loses(given, (read as Record<string, unknown>)[name]));
  if (lost.length > 0) throw refusedInput(Object.fromEntries(lost.map(([name]) => [name, [{ validator: 'format', message: 'cannot be read' }]])));
  return read;
}

function loses(given: unknown, read: unknown): boolean {
  if (given === null || given === undefined) return false;
  if (read === null || read === undefined) return true;
  return Array.isArray(given) && Array.isArray(read) && given.some((item, i) => loses(item, read[i]));
}

function keyOf(operation: TableOperation, view: unknown): string {
  return String((view as Record<string, unknown>)[operation.view[0]!]);
}

/** What a line of a status is refused for, when its own words are not to be kept. */
function plainDetail(status: number): string {
  switch (status) {
    case 401:
    case 403:
      return 'The person who started the import may not do this';
    case 404:
      return 'A row the line names is not there';
    case 409:
      return 'The line conflicts with a row that exists';
    default:
      return 'The line was refused';
  }
}

const BROKEN = 'The line breaks a rule of its table, or names a row that is not there';

/** The result of a refused line, without its values; throws a failure that is no line's. */
function refusalOf(error: unknown, line: Line): Result {
  // A rule of the table's no answer names: the line breaks it however often
  // it is tried.
  if (!(error instanceof HttpProblem) && databaseError(error)?.code.startsWith('23')) {
    return { outcome: 'refused', status: 409, code: 'conflict', detail: BROKEN };
  }
  if (!(error instanceof HttpProblem) || error.status < 400 || error.status >= 500) throw error;
  const { status, code, detail, errors } = problemBody(error, '');
  const kept: FieldErrors = {};
  for (const [path, rules] of Object.entries((errors ?? {}) as FieldErrors)) {
    const at = /^[A-Za-z_][A-Za-z0-9_]*(\[\d+\])*/u.exec(path)?.[0] ?? path;
    (kept[at] ??= []).push(
      ...rules.map(({ validator, message }) => ({ validator, message: repeats(message, line.words) ? 'does not meet this rule' : message }))
    );
  }
  const fields = Object.keys(kept).length > 0;
  return {
    outcome: 'refused',
    status,
    ...(code !== undefined ? { code } : {}),
    detail: fields ? REFUSED : repeats(detail, line.words) ? plainDetail(status) : detail,
    ...(fields ? { errors: kept } : {}),
  };
}

/** What kind of failure stopped a line, by names that hold none of its values. */
function kindOfError(error: unknown): string {
  const code = databaseError(error)?.code;
  if (code !== undefined) return `the database refused it (${code})`;
  if (error instanceof HttpProblem) return `it was answered ${error.status}`;
  return error instanceof Error ? error.name : 'an unknown error';
}
