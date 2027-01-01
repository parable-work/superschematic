const noopPropertyDecorator: PropertyDecorator = () => {};
const noopClassDecorator: ClassDecorator = () => {};

export interface VersionedPruneReference {
  /** Referencing table name (snake_case, as in DDL). */
  readonly table: string;
  /** Referencing table's column holding the versioned row key. */
  readonly keyColumn: string;
  /** Referencing table's column holding the pinned _version. */
  readonly versionColumn: string;
}

export interface VersionedOptions {
  readonly retentionDays?: number;
  readonly partitionBy?: "month";
  /**
   * Keep history rows whose (key, _version) pair is referenced by these tables
   * out of the generated prune function, so externally pinned row images
   * survive retention. Requires retentionDays.
   *
   * Takes one reference or a list of them: a versioned table can have several
   * independent readers of its historical rows, and each needs its own
   * exclusion. Declaring a second reference never displaces the first.
   *
   * Verification checks that this implies retentionDays, that every
   * identifier is snake_case (they are interpolated into DDL), and that no
   * reference is repeated. When the table is a DB type of the same schema, it
   * also checks that keyColumn has the versioned key's type and that
   * versionColumn is a Generic.Int64 column; a table outside the schema is
   * checked syntactically only. It cannot check the dangerous direction: a
   * table that declares retentionDays and has as-of readers but does NOT
   * declare the exclusion that protects them prunes their pinned images with
   * no diagnostic. Nothing in superschematic knows who reads a table's history, so that
   * one stays on the schema author and on repo-local tests.
   */
  readonly pruneKeepReferencedBy?: VersionedPruneReference | readonly VersionedPruneReference[];
  /**
   * Fields (schema field names) left out of every history image: the row an
   * insert or update records and a delete's tombstone. The history readers
   * return their zero value. The key, deletedAt and relations cannot be
   * excluded, and a @graphMember may exclude only fields whose conflict unit
   * is "excluded" and the audit fields.
   */
  readonly exclude?: readonly string[];
}

/**
 * One `column = setting` binding of a @projection row rule. `column` is an
 * `alias.field` reference to a schema field (camelCase): the alias is `base`
 * for the projection's source table or a `@join` alias. superschematic
 * resolves it to the SQL column and the cast; the declaration never carries
 * SQL.
 *
 * Generated as `column = current_setting(setting)::<column type>`. An unset
 * setting makes `current_setting` raise, so the view fails closed.
 * `optional: true` reads `NULLIF(current_setting(setting, true), '')`
 * instead, so an unset or empty setting matches no row; use it inside
 * `anyOf`, where another binding can admit the row.
 */
export interface ProjectionSettingBinding {
  readonly column: string;
  readonly setting: string;
  readonly optional?: boolean;
}

/** A structured call to a SQL function the migrations own. */
export interface ProjectionFunctionCall {
  /** `schema.function`; never SQL text. */
  readonly function: string;
  /** `alias.field` references, passed in order. No literals or expressions. */
  readonly args: readonly string[];
}

/** A literal the column is compared to. */
export type ProjectionLiteral = string | number | boolean;

/**
 * One row rule of a @projection view, all ANDed:
 *
 * - a binding `{ column, setting, optional? }`;
 * - `{ anyOf: [binding, binding, ...] }`, of which one must hold;
 * - a literal rule `{ column, isNull: true }`, `{ column, notNull: true }` or
 *   `{ column, equals: literal }`, which reads no setting;
 * - a function rule `{ function, args, requiredSettings }`: the function must
 *   return true, and every listed setting must be set;
 * - a set rule `{ column, inFunction, requiredSettings }`: the column must be
 *   in the set the function, which takes no arguments, returns. Postgres runs
 *   the function once per scan, not once per row (D127).
 */
export type ProjectionPredicate = (
  | ProjectionSettingBinding
  | { readonly anyOf: readonly ProjectionSettingBinding[] }
  | { readonly column: string; readonly isNull: true }
  | { readonly column: string; readonly notNull: true }
  | { readonly column: string; readonly equals: ProjectionLiteral }
  | (ProjectionFunctionCall & { readonly requiredSettings: readonly string[] })
  | {
      readonly column: string;
      /** `schema.function`, with no arguments; never SQL text. */
      readonly inFunction: string;
      readonly requiredSettings: readonly string[];
    }
) & {
  /**
   * Apply the rule only to rows where `when.column` equals `when.equals`;
   * every other row passes. Generated as
   * `(guard IS DISTINCT FROM 'literal' OR rule)`.
   */
  readonly when?: { readonly column: string; readonly equals: string };
};

/**
 * One ORDER BY term of a `collapse`: either `rank`, the column's literal
 * values in winning order (every other value ranks last), or a `direction`
 * with an optional `nulls` placement.
 */
export type ProjectionOrder =
  | { readonly column: string; readonly rank: readonly string[] }
  | {
      readonly column: string;
      readonly direction?: "asc" | "desc";
      readonly nulls?: "first" | "last";
    };

export interface ProjectionCollapse {
  /** The `alias.field` columns that identify one row (DISTINCT ON). */
  readonly by: readonly string[];
  /** Ranks the rows that share a key; the first wins. */
  readonly order?: readonly ProjectionOrder[];
}

export interface ProjectionOptions {
  /**
   * The Postgres schema the view is created in; readers address it as
   * `pool.name`. Unset creates the view beside the service's tables, as a
   * plain view the ORMs read (D90).
   */
  readonly pool?: string;
  /** The view's name inside the pool, or beside the tables. */
  readonly name: string;
  /**
   * The 14-digit version stamp of the generated migration pair, for a
   * migration runner of your own (a stack builds the view from its plan).
   * The first build that writes the pair records it in `projections.lock`;
   * a changed declaration then takes a new stamp, which check and build
   * name, since an applied migration is never rewritten (D102).
   */
  readonly migration: string;
  /**
   * The Postgres schema that holds the source table and every joined table,
   * for a database that keeps its tables in more than one schema. It
   * replaces the service's `outputs.sql.sourceSchema` for this view (D126).
   */
  readonly sourceSchema?: string;
  /** The row rules, all ANDed, in order. */
  readonly where?: readonly ProjectionPredicate[];
  /**
   * Keep one row per key: the view is generated with `DISTINCT ON (by)` and
   * `ORDER BY by, order`, so the first row in that order wins.
   */
  readonly collapse?: ProjectionCollapse;
  /**
   * Whether a reader may scan the view on a read replica of its database.
   * Omit it, or pass `true`, to allow the replica. Pass `false` for a view
   * whose rows must not lag a write: the Arrow schema then says so in
   * `projection.replica`, and a reader scans the primary (D121).
   */
  readonly replica?: boolean;
  /**
   * Creates a PostgreSQL materialized view instead of a plain view, with a
   * unique index on its key column so `refresh({ concurrently: true })` works.
   * Cannot bind Postgres session settings (`current_setting`) and requires a
   * non-nullable key column (#664).
   */
  readonly materialized?: boolean;
}

/**
 * Declares a projection view: a read-only relation over the source table
 * `TSource` (addressed as `base`) and any `@join` tables. The class fields
 * are the view's columns; each reads `base.<field>` unless `@column` says
 * otherwise. superschematic generates the Postgres view, its migration and
 * its Arrow schema from this one declaration. Only DB schemas declare
 * projections. A projection is never a table: the ORMs read it as a row
 * type of its own, through a read-only repository (D90).
 */
export function projection<TSource>(_options: ProjectionOptions): ClassDecorator {
  return noopClassDecorator;
}

/**
 * Adds a joined table to a @projection under `alias`. `on` maps
 * `alias.field` to `otherAlias.field` equalities (schema field names, not
 * SQL). `kind` defaults to "inner"; a "left" join makes every column read
 * through the alias nullable. An empty `on` joins every row of the table,
 * which is allowed only when the first `where` rule binds the base table's
 * key to a setting, so the base is one row (D122).
 */
export function join<TTable>(
  _alias: string,
  _on: Readonly<Record<string, string>>,
  _kind?: "inner" | "left",
): ClassDecorator {
  return noopClassDecorator;
}

/**
 * On a table's field, names the column it is stored in, which a to-one
 * relation's foreign key is itself (`@column("categoryId")`), in place of
 * the field's name in snake case (D85): a SQL identifier, quoted wherever
 * it must be. On a projection column, names the `alias.field` it reads
 * instead, or computes it with a SQL function the migrations own; a
 * function column has the field's declared type and nullability, which the
 * function must honor.
 */
export function column(_nameOrSource: string | ProjectionFunctionCall): PropertyDecorator {
  return noopPropertyDecorator;
}

/**
 * Names the table a DB type is stored in, in place of its name in snake
 * case (D85), as when the schema adopts a database that names its tables
 * otherwise: `@table("lineItem")`. A SQL identifier, quoted wherever it
 * must be.
 */
export function table(_name: string): ClassDecorator {
  return noopClassDecorator;
}

/**
 * An index's access method. `hnsw` and `ivfflat` index an `Embedding.Vector`
 * column with `dimensions`, and name the metric its nearest-neighbour
 * queries order by in `ops`: `vector_cosine_ops`, `vector_l2_ops` or
 * `vector_ip_ops`, or on a `@halfvec` column `halfvec_cosine_ops`,
 * `halfvec_l2_ops` or `halfvec_ip_ops`.
 */
export type IndexMethod = "btree" | "gin" | "gist" | "brin" | "hnsw" | "ivfflat";

/**
 * A key of an index that is an expression over the table's columns, such as
 * `{ fields: ["name"], expression: "lower(name)" }`. `fields` lists exactly
 * the fields whose columns the expression reads, none for one that reads
 * none; a column stands in it by its name in the database. It may hold
 * columns, texts, numbers, TRUE, FALSE, calls of functions,
 * `CAST(value AS text)`, parentheses, and the operators `||`, `->` and `->>`.
 */
export interface IndexExpression<T> {
  readonly fields: readonly (keyof T & string)[];
  readonly expression: string;
  /** The operator class of this key alone, in place of the index's `ops`. */
  readonly ops?: string;
  /** Orders the key from its highest value to its lowest, the rows without one last. */
  readonly desc?: boolean;
}

/**
 * A key of an index: a field, `"-"` before its name for descending order as
 * in `sortBy`, or an expression over the table's columns.
 */
export type IndexKey<T> = (keyof T & string) | `-${keyof T & string}` | IndexExpression<T>;

export interface IndexOptions<T = Record<string, unknown>> {
  readonly unique?: boolean;
  /**
   * Nulls collide in this unique index: two rows whose keys are both null
   * conflict (Postgres's `NULLS NOT DISTINCT`). Needs `unique: true`. The
   * sqlite dialect refuses it.
   */
  readonly nullsNotDistinct?: boolean;
  /** A purpose name: the index is `idx_<table>_<name>`, or `uq_` when unique. */
  readonly name?: string;
  /**
   * The access method. Unset picks one from the columns' types: GIST for
   * ltree and geometric types, GIN for JSONB, arrays and tsvector, else
   * BTREE.
   */
  readonly method?: IndexMethod;
  /**
   * The operator class every key is indexed with, such as `gin_trgm_ops`; on
   * a vector index, the metric's: `vector_cosine_ops`, `vector_l2_ops` or
   * `vector_ip_ops`, or `halfvec_cosine_ops`, `halfvec_l2_ops` or
   * `halfvec_ip_ops` on a `@halfvec` column.
   */
  readonly ops?: string;
  /** Makes the index partial: a raw SQL predicate over the table's columns, without WHERE. */
  readonly where?: string;
  /**
   * @deprecated An expression is a key of the index, `{ fields, expression }`.
   * The build refuses this option and prints the key that replaces it.
   */
  readonly expression?: string;
  /**
   * Fields whose values the index keeps beside its keys, so that a read of
   * these alone takes them from the index (Postgres's `INCLUDE`). They take
   * no part in its order or in what is unique. For `btree` and `gist`; the
   * sqlite dialect refuses it.
   */
  readonly include?: readonly (keyof T & string)[];
  /**
   * Makes a unique index of a table with `deletedAt` hold the deleted rows
   * too: no row takes the value of a deleted one. Without it, a unique index
   * holds the rows that are not deleted.
   */
  readonly includeDeleted?: boolean;
  /**
   * How a migration plan builds the index on a table that holds data: true,
   * the default, builds it concurrently, outside a transaction; false builds
   * it inside the step's transaction, which blocks writes while it builds.
   */
  readonly concurrently?: boolean;
  /**
   * An `hnsw` index's links per vector, pgvector's `m`: more find closer
   * neighbours and cost memory and build time. From 2 to 100; 16 unless set.
   */
  readonly m?: number;
  /**
   * An `hnsw` index's candidates per vector while it builds, pgvector's
   * `ef_construction`: at least twice `m`, up to 1000; 64 unless set.
   */
  readonly efConstruction?: number;
  /** An `ivfflat` index's lists, pgvector's `lists`: from 1 to 32768; 100 unless set. */
  readonly lists?: number;
}

/**
 * An index over the listed keys, in order, unique when asked: a field
 * (`"dueAt"`), a field in descending order (`"-dueAt"`), or an expression
 * (`{ fields: ["name"], expression: "lower(name)" }`).
 */
export function index<T>(
  _keys: readonly IndexKey<T>[],
  _uniqueOrOptions?: boolean | IndexOptions<T>,
): ClassDecorator {
  return noopClassDecorator;
}

/** The options of a piece of raw SQL a DB service runs (@rawSql). */
export interface RawSqlOptions {
  /** Names the piece in the migration model: a lowercase identifier, unique in the service. */
  readonly id: string;
  /**
   * The SQL: one or more statements separated by semicolons. A plan runs the
   * piece again when it changes, so each statement must be able to run again
   * over what it made: CREATE OR REPLACE, CREATE ... IF NOT EXISTS,
   * DROP ... IF EXISTS, REFRESH, COMMENT ON, GRANT, REVOKE,
   * INSERT ... ON CONFLICT, or a DO block.
   */
  readonly up: string;
  /** The SQL a plan runs when the piece is no longer declared, under the same rules. */
  readonly down?: string;
  /**
   * Where the piece runs: `"tables"`, after the tables and before the
   * indexes; `"indexes"`, the default, after every object the schema
   * declares; or another piece's id, right after that piece.
   */
  readonly after?: "tables" | "indexes" | (string & {});
  /** The dialects it runs on; unset is every dialect the service is built for. */
  readonly dialects?: readonly ("postgres" | "sqlite")[];
  /**
   * Table columns this raw SQL depends on, each as `"table.column"` (for
   * example, `"line_item.amount_cents"`). A migration plan also scans the
   * SQL for table and column references, so `reads` is only needed when a
   * column dependency is hidden inside a dynamic statement or function body.
   */
  readonly reads?: readonly string[];
}

/**
 * Raw SQL the DB service runs after the objects its schema declares: a
 * function, a materialized view, an extension. create.sql includes it, and a
 * migration plan runs it when it is new or changes, and its down when it is
 * gone. The class it is written on is only where it lives.
 */
export function rawSql(_options: RawSqlOptions): ClassDecorator {
  return noopClassDecorator;
}

/** Keeps every version of a row: a history table, and writes fenced by version. */
export function versioned<TFunction extends Function>(target: TFunction): void;
export function versioned(_options?: VersionedOptions): ClassDecorator;
export function versioned<TFunction extends Function>(_arg?: VersionedOptions | TFunction): ClassDecorator | void {
  if (typeof _arg === "function") {
    return;
  }
  return noopClassDecorator;
}

/**
 * Gives a DB table the _version column, the trigger that bumps it on every
 * update and the fenced writes UpdateOneIfVersion and DeleteOneIfVersion,
 * with no history. @versioned implies it, so a type carries one or the other.
 */
export const optimistic: ClassDecorator = noopClassDecorator;

/** A schema class, referenced as a value in a decorator argument. */
export type SchemaClass = abstract new (...args: never[]) => unknown;

/** The options of a queue: how often a failed message is retried, and when, and how long a done one stays. */
export type QueueOptions = {
  /** How many times a message whose handler fails is handled again before it is dead; five unless set. */
  readonly retries?: number;
  /**
   * How long a message that failed once waits before it is due again, a duration of whole seconds (`"30s"`, `"5m"`);
   * thirty seconds unless set. Each later failure doubles the wait, up to maxBackoff.
   */
  readonly backoff?: string;
  /** The longest wait a failure doubles to, a duration of whole seconds, the backoff or more; an hour unless set, or the backoff when that is longer. */
  readonly maxBackoff?: string;
  /** How long a claim holds a message unless its worker extends it, a duration of whole seconds; a minute unless set. */
  readonly lease?: string;
  /** How long a done message stays before a worker removes it, a duration of whole seconds (`"168h"`); `"0s"` removes it when it is done; a week unless set. Dead messages stay. */
  readonly retain?: string;
  /**
   * The message's field that keys it, a required scalar or enum field, or a list of two or more such fields
   * (`["warehouse", "sku"]`), which key it together: two messages share a key when they agree on every one. It
   * takes effect with `onDuplicate` `"replace"` or `"skip"`, and with `serialize`.
   */
  readonly key?: string | readonly [string, string, ...string[]];
  /**
   * What an enqueue does when a ready message holds its key: `"append"` adds another, as a queue without a key
   * does; `"replace"` overwrites the ready one with the new message, due at once with no attempts; `"skip"`
   * keeps the ready one and adds none. `"append"` unless set.
   */
  readonly onDuplicate?: QueueOnDuplicate;
  /** Hold the queue to one claim per key at a time: no worker claims a message whose key another claim holds. */
  readonly serialize?: boolean;
};

/** What an enqueue does when a ready message holds its key. */
export type QueueOnDuplicate = "append" | "replace" | "skip";

/**
 * Declares a queue of the DB service whose class is its message
 * (docs/stack-model.md, section 8.8). The class's fields are the message's;
 * the database holds the queue in a table of its own, and an API's
 * `@worker` handles its messages:
 *
 * ```ts
 * @queue({ retries: 5, backoff: "30s" })
 * export abstract class OrderPlaced {
 *   orderId: Identity.UUID;
 * }
 * ```
 */
export function queue(_options?: QueueOptions): ClassDecorator {
  return noopClassDecorator;
}

/** A write to a table's rows that an `@enqueueOnChange` trigger enqueues on. */
export type EnqueueWrite = "insert" | "update" | "delete";

/**
 * A condition the row must meet for the trigger to enqueue (D80, #659): null
 * checks (`isNull`, `notNull`), equality (`equals`, `notEquals`), membership
 * (`in`, `notIn`), or ordered bounds (`gt`, `gte`, `lt`, `lte`). The row is
 * the one written, or for a delete the one deleted. `notEquals` and `notIn`
 * keep NULL rows (matching D112).
 */
export type EnqueueCondition<TTable = any> =
  | { readonly field: TableField<TTable>; readonly isNull: true }
  | { readonly field: TableField<TTable>; readonly notNull: true }
  | { readonly field: TableField<TTable>; readonly equals: string | number | boolean }
  | { readonly field: TableField<TTable>; readonly notEquals: string | number | boolean }
  | { readonly field: TableField<TTable>; readonly in: readonly (string | number | boolean)[] }
  | { readonly field: TableField<TTable>; readonly notIn: readonly (string | number | boolean)[] }
  | { readonly field: TableField<TTable>; readonly gt: number | string }
  | { readonly field: TableField<TTable>; readonly gte: number | string }
  | { readonly field: TableField<TTable>; readonly lt: number | string }
  | { readonly field: TableField<TTable>; readonly lte: number | string };

/** A field of the table, by its name: any name unless the table's class is given as a type argument. */
export type TableField<TTable> = keyof NoInfer<TTable> & string;

/** The options of `@enqueueOnChange`. */
export interface EnqueueOnChangeOptions<TMessage, TTable = any> {
  /** The writes that enqueue. */
  readonly on: readonly EnqueueWrite[];
  /** The table's fields whose change makes an update enqueue; every update enqueues unless set. */
  readonly fields?: readonly TableField<TTable>[];
  /** The conditions the row must meet, all of them. */
  readonly when?: readonly EnqueueCondition<TTable>[];
  /** Each field of the message the trigger sets, and the table's field whose value it takes. */
  readonly message: { readonly [K in keyof TMessage]?: TableField<TTable> };
  /**
   * Delay in whole seconds before the enqueued message becomes due (#659).
   * Omit or pass `0` to enqueue due immediately.
   */
  readonly delaySeconds?: number;
  /**
   * The migration step that creates the trigger on a table that has rows also enqueues one message for each row
   * that meets `when`, as an insert of it would, under the queue's `onDuplicate`. Without it only writes after the
   * trigger exists enqueue; `superschematic stack queue backfill` enqueues for the rows already there. Needs an
   * insert or an update among `on`.
   */
  readonly backfill?: boolean;
  /**
   * When `when` changes on an existing trigger, the migration step that updates the trigger also enqueues one
   * message for each row that meets the new `when`, under the queue's `onDuplicate`. Without it, changing `when`
   * updates the trigger only, even when `backfill` is true. Needs an insert or an update among `on`.
   */
  readonly backfillOnWhenChange?: boolean;
  /**
   * On a UserRole table, `"grants"`: the trigger is its grants', on the user model's UserRoleGrant table, whose
   * fields `fields`, `when` and `message` name (`id`, `user`, `role`, `grantedAt`), so granting a role and revoking
   * it raise the event whatever writes the grant (#625). The loader copies it onto UserRoleGrant.
   */
  readonly of?: "grants";
}

/**
 * Enqueues a message of a queue of the DB service after a write to the table's rows, whatever wrote it: a
 * trigger of the database runs in the writer's transaction, so the message commits with the write. Under the
 * queue's `onDuplicate`, repeated writes keep one ready message per key:
 *
 * ```ts
 * @enqueueOnChange(EmbedLineItem, {
 *   on: ["insert", "update"],
 *   fields: ["category"],
 *   when: [{ field: "category", notNull: true }],
 *   message: { lineItemId: "id" },
 * })
 * export abstract class LineItem { ... }
 * ```
 */
export function enqueueOnChange<TMessage, TTable = any>(
  _queue: abstract new (...args: never[]) => TMessage,
  _options: EnqueueOnChangeOptions<TMessage, TTable>,
): ClassDecorator {
  return noopClassDecorator;
}

/**
 * Options for `@notifyChanges` (#696): emits a Postgres `pg_notify` trigger on
 * the table after each insert, update, or delete so `@subscribable` read
 * operations wake up when rows change.
 */
export interface NotifyChangesOptions<TTable = any> {
  /**
   * Optional fields or to-one relation keys (such as `"customerId"`,
   * `"assigneeId"`, or `"createdBy"`) whose values are included in the
   * notification's `by` object so narrowed subscriptions wake only on matching
   * rows.
   */
  readonly by?: readonly (TableField<TTable> | (string & {}))[];
}

/**
 * Emits a Postgres `pg_notify` trigger on the table after each insert, update,
 * or delete so `@subscribable` API read operations over it receive change
 * notices (#696). Each notice carries only the table name, row key, and any
 * columns listed in `by` -- never row data.
 */
export function notifyChanges<TTable = any>(_options?: NotifyChangesOptions<TTable>): ClassDecorator {
  return noopClassDecorator;
}

/** The fields of a type, as a query's options name its params' and row's fields. */
export type QueryField<T> = Extract<keyof T, string>;

/** One sort option of a paged query's orderBy: the row fields it orders and pages by, including the page's tiebreaker key. */
export interface QueryPageOrder<TRow = unknown> {
  /** The row fields the rows are ordered and paged by for this option, including the page's tiebreaker key: ["amount", "id"]. */
  readonly key: readonly QueryField<TRow>[];
  /** Orders by the key descending. */
  readonly desc?: boolean;
}

/** A query's safe dynamic sort (@query's orderBy). */
export interface QueryOrderBy<TParams, TRow = unknown> {
  /** The parameter that picks the order: an enum field of the params. Written as :param in an unpaged query's SQL; omitted from a paged query's SQL. */
  readonly param: QueryField<TParams>;
  /** Each value of the enum and its fixed ORDER BY fragment (unpaged), or its keyset key and direction (paged). No caller text reaches the SQL. */
  readonly options: Readonly<Record<string, string | QueryPageOrder<TRow>>>;
  /** The option a null param picks; required when the param may be null. */
  readonly default?: string;
}

/** A query's keyset paging (@query's page), as findPage pages a table (D60). */
export interface QueryPage<TRow> {
  /** The row fields the rows are ordered and paged by, which together tell every row apart: ["date", "id"]. When orderBy is also set, these fields are the required tiebreaker key included in every order option. */
  readonly key: readonly QueryField<TRow>[];
  /** Orders by the key descending. */
  readonly desc?: boolean;
}

/** The options of a declared query (@query). */
export interface QueryOptions<TParams, TRow> {
  /** The query's function in the ORMs, orm.queries.<name>: a lower camel case identifier; the class's name, lower camel case, unless set. */
  readonly name?: string;
  /**
   * One SQL statement, each parameter a params field written :field. Every
   * field of the params is used and every :name is a field; a :: cast and a
   * string literal are not parameters. Each result column is a row field,
   * by the field's column name (snake case unless @column names it). A
   * template literal may interpolate string constants, a const declared
   * with a string or with such a template, in this file or one it imports,
   * so queries share a filter: `${DASHBOARD_FILTER} GROUP BY 1`.
   */
  readonly sql: string;
  /** Row fields the query vouches are never null, which Postgres cannot tell (an aggregate, a computed column); a `-- @notNull field` comment says the same. */
  readonly notNull?: readonly QueryField<TRow>[];
  /** An enum parameter that picks one of fixed ORDER BY fragments, or keyset orders on a paged query. */
  readonly orderBy?: QueryOrderBy<TParams, TRow>;
  /** Reads the rows a page at a time by a keyset of row fields. */
  readonly page?: QueryPage<TRow>;
  /**
   * What a call answers: "many", the rows, unless set; "one", the one row,
   * which fails when the statement reads none (NotFoundError, ErrNotFound)
   * or more than one (TooManyRowsError, ErrTooManyRows); "optional", the
   * row or null, which fails when it reads more than one. A statement whose
   * top level groups, is a UNION, or reads a set-returning function may
   * return more than one row, so neither takes it unless it ends LIMIT 1.
   */
  readonly returns?: "many" | "one" | "optional";
  /** The dialects it runs on; unset is every dialect the service is built for. */
  readonly dialects?: readonly ("postgres" | "sqlite")[];
}

/**
 * A named SQL statement of the DB service, checked against the database
 * model and generated as a typed function of both ORMs (D86):
 * `orm.queries.<name>(params)` in TypeScript, `Queries.<Name>(ctx, params)`
 * in Go. TParams and TRow are types of the schema, a class or an object
 * type alias each, which are no tables. `superschematic queries verify`
 * prepares the statement on Postgres and records what it described in the
 * service's queries.lock.
 *
 * ```ts
 * @query<CategoryTotalsParams, CategoryTotalsRow>({
 *   name: "categoryTotals",
 *   sql: `SELECT c.id AS category_id, SUM(li.amount)::bigint AS spent
 *         FROM line_item li JOIN category c ON c.id = li.category_id
 *         WHERE li."date" BETWEEN :start AND :end GROUP BY 1`,
 *   notNull: ["spent"],
 * })
 * export abstract class CategoryTotals {}
 * ```
 */
export function query<TParams, TRow>(_options: QueryOptions<TParams, TRow>): ClassDecorator {
  return noopClassDecorator;
}

/** Signed decision receipt configuration for @versionGraph releases (#925). */
export interface VersionGraphReceiptsOptions {
  /** Append-only table storing signed release decision receipts. */
  readonly table: string;
  /** When true, also emit signed receipts when a release is refused. */
  readonly recordRefusals?: boolean;
  /** Name of a Secret<string> field in @envVars holding the Ed25519 signing key. */
  readonly signingKeyEnv?: string;
}

/** A JSON value in a @versionGraph epoch step. */
export type VersionGraphEpochValue =
  | string
  | number
  | boolean
  | null
  | readonly VersionGraphEpochValue[]
  | { readonly [key: string]: VersionGraphEpochValue };

/**
 * One change to every row of a kind written before a step's epoch. Each
 * names database columns as the row has them when it runs, which may be
 * ones the schema no longer has.
 */
export type VersionGraphEpochTransform =
  /** Gives the value of column `from` to column `to`. */
  | { readonly rename: { readonly from: string; readonly to: string } }
  /** Takes the column off the row. */
  | { readonly drop: { readonly column: string } }
  /** Gives the column a value, not null, where it is absent or null. */
  | { readonly fill: { readonly column: string; readonly value: VersionGraphEpochValue } }
  /** Replaces a value of the column by its `[old, new]` pair. */
  | {
      readonly map: {
        readonly column: string;
        readonly values: readonly (readonly [old: VersionGraphEpochValue, new: VersionGraphEpochValue])[];
      };
    };

/** How the rows a commit of an older schema epoch pinned read at `epoch`. */
export interface VersionGraphEpochStep {
  /** From 1 to the graph's `schemaEpoch`. */
  readonly epoch: number;
  /**
   * The transforms of each kind whose rows change, in the order they run,
   * by the kind's name: the member class's in snake case.
   */
  readonly kinds: Readonly<Record<string, readonly VersionGraphEpochTransform[]>>;
}

export interface VersionGraphOptions {
  /**
   * Prefixes the generated graph tables (snake_case) and types (PascalCase).
   * Defaults to the root's name.
   */
  readonly name?: string;
  /** Recorded on every commit of the graph. Defaults to 0. */
  readonly schemaEpoch?: number;
  /**
   * How a commit written at an older schema epoch reads: one step for each
   * epoch whose rows changed shape, in rising order. Raise `schemaEpoch` and
   * add its step in the change that changes the member; keep every step
   * while commits from before it remain, and never add or edit one at an
   * epoch already deployed.
   *
   * ```ts
   * @versionGraph({
   *   schemaEpoch: 1,
   *   epochs: [{ epoch: 1, kinds: { step: [{ rename: { from: "text", to: "instruction" } }] } }],
   * })
   * ```
   */
  readonly epochs?: readonly VersionGraphEpochStep[];
  /**
   * A commit this many commits past the nearest snapshot on its chain is
   * snapshotted, so reading its tree stops there. Positive; defaults to 64.
   */
  readonly snapshotEvery?: number;
  /**
   * A `@queue` class of the schema. Each commit written to the graph
   * enqueues its message in the transaction that wrote it: its `root` and
   * `commit` fields take the commit's root and id, and its `ref` and
   * `sequence` fields, when it declares them, the commit's ref and its
   * sequence, null on a commit that is not tagged.
   */
  readonly enqueueOnCommit?: SchemaClass;
  /**
   * A `@queue` class of the schema. A root's release written or moved to
   * another commit enqueues its message in the transaction that moved it:
   * its `root` and `commit` fields take the pointer's.
   */
  readonly enqueueOnRelease?: SchemaClass;
  /**
   * Emits signed, offline-verifiable decision receipts for graph releases
   * (#925, D138).
   */
  readonly receipts?: VersionGraphReceiptsOptions;
}

/**
 * Containment: the field `key` holds the parent row's entityKey, and `of` is
 * a member type of the same graph, the member itself included.
 */
export interface GraphParent {
  readonly key: string;
  readonly of: SchemaClass;
}

export interface GraphMemberOptions {
  /** The graph's root: the @versionGraph type. */
  readonly graph: SchemaClass;
  readonly parent?: GraphParent;
  /** The field that orders siblings: a Generic.Int64, or a string that holds an order key. */
  readonly order?: string;
  /** At most one live row of the kind per ref. */
  readonly singleton?: boolean;
  /**
   * Keeps the rows of each root's released tree of the kind in a table of
   * their own, `<Member>Released`, which the graph's release rewrites. The
   * ORM reads it and writes nothing to it.
   */
  readonly released?: boolean;
  /**
   * `"member"` makes the member's whole row one conflict unit: two
   * different edits of one entity are one conflict, at path `""`, which
   * lists the fields that differ and is settled by taking a side.
   */
  readonly conflictUnit?: "member";
  /**
   * Groups of the member's content fields that merge as one unit each,
   * by group name: two sides that change a group differently, in
   * whichever of its fields, are one conflict at `/<group>`, which lists
   * the fields that differ. A group's name is no field of the member, and
   * a field is in at most one group.
   */
  readonly conflictGroups?: Readonly<Record<string, readonly string[]>>;
}

/**
 * The merge unit of a graph member's field. `atomic` (the default) is the
 * whole field; `keyed` is each top-level key of a JSON object; `jsonSchema`
 * treats a JSON Schema object as units; `excluded` is not content.
 */
export type ConflictUnitStrategy = "atomic" | "keyed" | "jsonSchema" | "excluded";

/**
 * Marks the root of a version graph: the stable identity its member rows
 * and generated graph tables reference. The root has one UUID @key and is
 * never overlaid. superschematic generates the graph's ref, commit and
 * patch tables and their enums from the declarations.
 */
export function versionGraph<TFunction extends Function>(target: TFunction): void;
export function versionGraph(_options?: VersionGraphOptions): ClassDecorator;
export function versionGraph<TFunction extends Function>(_arg?: VersionGraphOptions | TFunction): ClassDecorator | void {
  if (typeof _arg === "function") {
    return;
  }
  return noopClassDecorator;
}

/**
 * Marks an entity kind of a version graph. The member must be @versioned,
 * with one UUID @key, exactly one relation to the root and no deletedAt.
 * superschematic adds its entityKey, ref and deletedOnRef fields.
 */
export function graphMember(_options: GraphMemberOptions): ClassDecorator {
  return noopClassDecorator;
}

/** Sets the merge unit of a graph member's field. */
export function conflictUnit(_strategy: ConflictUnitStrategy): PropertyDecorator {
  return noopPropertyDecorator;
}

/** The table's primary key; in the engine, a unique field. */
export const key: PropertyDecorator = noopPropertyDecorator;
/** A unique constraint on the column; in the engine, unique within a namespace, which lookup reads by. */
export const unique: PropertyDecorator = noopPropertyDecorator;
/** Joins the field into the table's trigram-indexed `search_text` column. */
export const searchField: PropertyDecorator = noopPropertyDecorator;
/**
 * Maintains a deterministic keyed HMAC-SHA256 digest of an `Encrypted<T>`
 * field in a companion `<column>_bidx` indexed column for equality lookups
 * (`eq`, `in`, `isNull`) across key rotations (#661).
 */
export const blindIndex: PropertyDecorator = noopPropertyDecorator;
/**
 * Stores the field as JSONB; on a class, makes the class a JSON shape,
 * never a table, whose every field that holds it is a JSONB column, as
 * `@jsonField` from `@superschematic/schema` does. A class with no `@key`
 * that only `@jsonField` fields (and other shapes) hold is one without it.
 */
export const jsonField: ClassDecorator & PropertyDecorator = (() => {}) as ClassDecorator & PropertyDecorator;

/** The options of {@link block}. */
export interface BlockOptions {
  /**
   * What the block holds: `"none"`, a block that is whole in itself, or
   * `"blocks"`, any number of blocks, none included. A block has no parts
   * it must have or that come in an order, since two people's edits,
   * merged, could leave it without one.
   */
  readonly content: "none" | "blocks";
}

/**
 * Declares a block a `RichText` field may hold (#1348): `RichText<{ blocks:
 * [InvoiceCard] }>`. The class is the block's type in a document and its
 * fields are the block's attributes, each a string, a number, a boolean, an
 * enum or a list of those. A `Relation<T>` field holds T's key and counts
 * as a reference to the row; it makes no column. The class is no table, and
 * no other field may have it as its type. It needs a name that no standard
 * block has in any case of its letters, so not `Table` or `Columns`.
 */
export function block(_options: BlockOptions): ClassDecorator {
  return noopClassDecorator;
}

/**
 * Marks a field that @source projections are expected to carry. A projection
 * omitting the field draws a verification warning instead of the usual
 * silent removal.
 */
export const sourceMustProject: PropertyDecorator = noopPropertyDecorator;

/**
 * Stores an `Embedding.Vector` with `dimensions` in pgvector's
 * `halfvec(n)`, half-precision numbers, in place of `vector(n)`: half the
 * space, about three significant digits a number, and no number past
 * ±65504, which Postgres refuses. A vector index over it takes up to 4000
 * dimensions, where a `vector`'s takes 2000, and names a `halfvec_*_ops`
 * operator class: `halfvec_cosine_ops`, `halfvec_l2_ops` or
 * `halfvec_ip_ops`. On a list of vectors the column is `halfvec(n)[]`.
 * Postgres alone stores it, as it does every vector.
 */
export const halfvec: PropertyDecorator = noopPropertyDecorator;
