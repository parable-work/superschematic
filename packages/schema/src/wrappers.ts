/**
 * The rules `Validate<T, C>` adds, which every generated decoder checks:
 * `min` and `max` bound a number, `minLength` and `maxLength` a text,
 * `listMin` and `listMax` a list's length, and `pattern` is a regular
 * expression a text must match. `precision` and `scale` bound a
 * `Generic.Decimal`'s digits, in all and after the point, and make a DB
 * column `NUMERIC(p,s)`; `dimensions` is an `Embedding.Vector`'s length,
 * and makes a DB column `vector(n)`. `in` names the members of an enum that
 * the value may hold: `Validate<Kind, { in: [Kind.Album, Kind.Photo] }>`.
 * The generated types stay the whole enum.
 */
export type ValidateConfig<T = unknown> = {
  readonly min?: number;
  readonly max?: number;
  /** Largest multipart upload in bytes; only on a file-upload scalar field. */
  readonly uploadMaxBytes?: number;
  readonly minLength?: number;
  readonly maxLength?: number;
  readonly listMin?: number;
  readonly listMax?: number;
  readonly pattern?: string;
  readonly format?: string;
  /** The digits a `Generic.Decimal` holds in all; only on a `Generic.Decimal` field. */
  readonly precision?: number;
  /** The digits a `Generic.Decimal` holds after the point, 0 unless set; needs `precision`. */
  readonly scale?: number;
  /** The length of every `Embedding.Vector` value; only on an `Embedding.Vector` field. */
  readonly dimensions?: number;
  /** The members of the value's enum that it may hold; only on one value of an enum. */
  readonly in?: EnumPart<T>;
};

/** Members of the enum `T`, as a list, and never for a type that is no enum. */
type EnumPart<T> = [Bare<T>] extends [string]
  ? string extends Bare<T>
    ? never
    : [Bare<T>] extends [{ readonly __brand: string }]
      ? never
      : readonly Bare<T>[]
  : unknown extends T
    ? readonly unknown[]
    : never;

/**
 * The phantom base of every wrapper below: it carries the wrapped type and
 * is never set. A wrapper is an intersection with T, from which a
 * conditional type cannot take T back; through the base it can
 * (`F extends Wrapped<infer T> ? T : F`), so a mapped type unwraps a field's
 * type, as `@superschematic/stack` types an environment's `env`.
 */
export type Wrapped<T> = { readonly __wrapped: T };

/** A field's type without null, undefined and the wrappers around it. */
export type Bare<F> = NonNullable<F> extends Wrapped<infer T> ? Bare<T> : NonNullable<F>;

/**
 * The decoders fill in `V` when a payload leaves the field out. On a required date, time or timestamp field of a
 * DB table, `"now"` is the time of the insert: the column's DEFAULT is CURRENT_TIMESTAMP, CURRENT_DATE or
 * CURRENT_TIME, and an ORM create may leave the field unset. No other such column has a default.
 */
export type Default<T, V> = T & Wrapped<T> & { readonly __default: V };
export type PlatformDefault<T> = T & Wrapped<T> & { readonly __platformDefault: true };
/** The field may be absent or null; `name?: T` means the same. */
export type Nullable<T> = T | null;
/** `T` with the rules of `C` (ValidateConfig), which every generated decoder checks. */
export type Validate<T, C extends ValidateConfig<T>> = T & Wrapped<T> & { readonly __validate: C };
/** A value kept out of logs: mask helpers clear it, and an `@envVars` loader marks it secret. */
export type Secret<T> = T & Wrapped<T> & { readonly __secret: true };
/**
 * An `@envVars` field the service reads again while it runs: the env loaders
 * hold it in a Live handle whose `apply` takes a new value with no restart.
 * A `Secret<T>` field cannot be one; a credential changes with a restart.
 */
export type Runtime<T> = T & Wrapped<T> & { readonly __runtime: true };
/**
 * A field that is present with the value null and nothing else, such as a
 * time that is not known and must say so. It takes no wrapper, default or
 * rule, and is no list element or Record value.
 */
export type RequiredNull = null;
/**
 * A discriminated-union field type (D149), declared as an exported alias:
 * `export type StepResult = Variant<"kind", { verify: VerifyResult; review: ReviewResult }>`.
 * A field of type `StepResult` holds the member its sibling field `kind`
 * names by value: a `VerifyResult` while `kind` is `"verify"`, a
 * `ReviewResult` while it is `"review"`, and nothing while `kind` holds
 * any other value or none. `By` names a string or enum field of every type
 * that holds such a field, and each key of `Arms` is a value of it. Every
 * generated validator checks the field by its sibling (the rule
 * `variant`), a Postgres or SQLite CHECK holds its column to the arms, and
 * each ORM and SDK types it as the union of the arms. A variant union is
 * one field's type: no list, map, argument or result is of it.
 */
export type Variant<By extends string, Arms extends { readonly [value: string]: object }> = Arms[keyof Arms] &
  Wrapped<Arms[keyof Arms]> & { readonly __variantBy: By };

// The options of RichText: blocks are the project's own @block classes a
// document may hold, beside the standard blocks every document may.
export type RichTextOptions = { readonly blocks?: readonly unknown[] };
// The field holds a document (#1348): headings, lists, tables, toggles,
// images and the rest, with marks on their text, as ProseMirror writes it in
// JSON. A table's field takes it from @superschematic/db, which exports it
// too. An API's view of the field and its input types take it from here, and
// written alone it has its column's blocks. The column is JSONB on Postgres
// and TEXT on SQLite, and every write is held to the document's rules. Under
// Collaborative its edits merge; without it a write replaces the document
// whole. Opts is a constrained phantom, which the loader reads from the
// written type, as Relation's is.
export type RichText<Opts extends RichTextOptions = {}> = { readonly __richText: true };
