/** Read the argument from the query string. */
export type QueryParam<T> = T & { readonly __queryParam: true };
/** The operation's request body travels as an encrypted envelope. */
export type EncryptedField<T> = T & { readonly __encrypted: true };

/** Which operation lists a reference's targets, and which of their fields it holds and shows (D61). */
export type RefersToConfig<Target> = {
  /** The operation that lists the targets: "listProducts" or "ProductCatalog.listProducts". The API's one operation that lists them when unsaid. */
  readonly options?: string;
  /** The target's field the value holds: "id" unsaid. */
  readonly value?: keyof Target & string;
  /** The target's field that names an item: its @display titleField unsaid. */
  readonly label?: keyof Target & string;
};

/**
 * A value that names an item of Target, as an operation of this API lists
 * it (D61): `RefersTo<Identity.UUID, ProductView>`, or with its config,
 * `RefersTo<Identity.UUID, ProductView, { options: "listProducts" }>`. A
 * list refers element by element: `RefersTo<Identity.UUID, ProductView>[]`.
 */
export type RefersTo<T, Target, C extends RefersToConfig<Target> = {}> = T & {
  readonly __refersTo: { readonly target: Target; readonly config: C };
};

/**
 * The operation's search text: an optional query parameter whose words each
 * item's searchable text contains (D62). An operation takes one.
 */
export type SearchQuery<T extends string = string> = (T & { readonly __queryParam: true; readonly __search: true }) | null;

/**
 * The order a paged list is read in (D60, amended): a field Fields names,
 * ascending, or after a "-", descending; ties break by the item's id in
 * the same direction. A field that may be null sorts its items with no
 * value last, in either direction (D112). @paginated's defaultSort is the
 * order when none is sent. An operation takes one.
 */
export type SortBy<Item, Fields extends readonly (keyof Item & string)[]> =
  | ((Fields[number] | `-${Fields[number]}`) & { readonly __queryParam: true; readonly __sortBy: Fields })
  | null;

/**
 * The filters a list takes (D106): Fields names the fields of Item a
 * caller may filter by, `filter: FilterBy<IssueView, ["assigneeId",
 * "priority"]>`. On the wire each is `filter[field]=value` for equality
 * or `filter[field][op]=value` for an operator, and all of them hold at
 * once. A field's operators follow its type: `eq` and `in` on every
 * field, with `ne` and `notIn`, which keep the items those two leave out,
 * an item whose field is null among them (D112); `gt`, `gte`, `lt` and
 * `lte` on a number, a date and a time, `contains` on text, and `isNull`
 * on a field that may be null. An
 * implementation takes the filter typed, a member per field. An operation
 * takes one.
 *
 * Paths, on a list of a `@source` view, name fields of related rows
 * (#811), each under a name of its own: `FilterBy<IssueView, ["status"],
 * { teamKey: "team.key"; commentBody: "comments.body" }>`. A path steps
 * through the table's to-one and one-to-many relations to a field of the
 * table it reaches, as a row rule's does, and takes that field's
 * operators. An item matches when some related row matches, a related row
 * the caller may read; `ne` and `notIn` keep the items no related row
 * matches `eq` and `in` on, and `isNull` asks whether any related row
 * holds a value.
 *
 * Options, `{ or: true }`, let a request send groups of filters of which
 * one must hold (#816): `FilterBy<IssueView, ["assigneeId", "createdBy"],
 * {}, { or: true }>`. The filter then takes `or`, a list of at most five
 * groups, each a filter of the same fields whose members all hold; one
 * group must hold, beside every filter outside the list. On the wire a
 * group's filter is `filter[or][0][assigneeId]=…`, and its filters count
 * toward the 50 a request may hold. A group holds no `or` of its own.
 */
export type FilterBy<
  Item,
  Fields extends readonly (keyof Item & string)[],
  Paths extends { readonly [Name: string]: string } = {},
  Options extends { readonly or?: boolean } = {}
> =
  | ({ readonly [Field in Fields[number] | (keyof Paths & string)]?: unknown } & {
      readonly __queryParam: true;
      readonly __filterBy: Fields;
      readonly __filterPaths: Paths;
      readonly __filterOptions: Options;
    })
  | null;

/** The constraints of a FileUpload field (D81); each one unsaid admits any. */
export type FileUploadConfig = {
  /** The largest file, in bytes: 100 MiB unsaid. */
  readonly maxBytes?: number;
  /** The media types the part's Content-Type may name, without parameters: ["text/csv"]. */
  readonly contentTypes?: readonly string[];
  /** The extensions the part's filename may end in, with the dot, in any case: [".csv", ".ofx"]. */
  readonly extensions?: readonly string[];
};

/**
 * A field of an operation's input type that is a file (D81): the request
 * is multipart/form-data, the file travels as a part of its own named as
 * the field, and the input's other fields as JSON in the `data` part.
 * The implementation receives the file in `args.files`, and an SDK takes
 * it as a File or Blob: `statement: FileUpload<{ maxBytes: 5242880; extensions: [".csv"] }>`.
 */
export type FileUpload<C extends FileUploadConfig = {}> = string & { readonly __fileUpload: C };

/** What a FileDownload result answers (D81). */
export type FileDownloadConfig = {
  /** The body's media type, as Content-Type carries it: "text/csv" or "text/csv; charset=utf-8". */
  readonly contentType: string;
  /**
   * The media types the implementation may answer in place of contentType
   * (D141): ["image/png", "image/jpeg"]. One it names outside the list is
   * a 500.
   */
  readonly contentTypes?: readonly string[];
  /** The filename Content-Disposition offers when the implementation names none: "orders.csv". */
  readonly filename?: string;
  /**
   * "attachment" (the default), a file a browser saves, or "inline", one a
   * page shows (D141).
   */
  readonly disposition?: 'attachment' | 'inline';
  /** The answer's Cache-Control, sent as written (D141); no-store when absent. */
  readonly cacheControl?: string;
  /**
   * true answers the file with Content-Security-Policy: sandbox and
   * Cross-Origin-Resource-Policy: same-origin (D141); a list adds its
   * tokens to the policy: ["allow-scripts"]. A Content-Security-Policy
   * the implementation names among the file's headers adds its other
   * directives after the sandbox, which stays the one written here.
   */
  readonly sandbox?: boolean | readonly string[];
};

/**
 * An operation's result that is a file, not JSON (D81): the route answers
 * its bytes with Content-Type and Content-Disposition, and an SDK returns
 * them as a Blob with the filename: `exportOrders(): FileDownload<{ contentType: "text/csv" }>`.
 */
export type FileDownload<C extends FileDownloadConfig> = { readonly __fileDownload: C };
