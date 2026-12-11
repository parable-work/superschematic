---
title: Arrays of arrays
description: Declare a list of lists (T[][]) in TypeScript, JSON or YAML schemas; what each generator writes for it, where it is accepted and refused, and how it is validated.
sidebar:
  order: 5
---

A field type can be a list of lists, `T[][]`: grid rows of cells, a
polygon as a list of points, batches of vectors. `T` is anything a `T[]`
takes: a scalar, an enum, an object type or a union. Nesting stops at two
levels. For anything deeper, declare a named object type for the inner
list.

## Declare one

In a TypeScript schema, every spelling of a list of lists loads the same
way:

```ts
import { Nullable, Validate } from "@superschematic/schema";
import { Point, Shade } from "./drawing.schema";

export abstract class Drawing {
  // One inner list per grid row.
  labels: string[][];
  shades: Array<Array<Shade>>;
  polygons: Array<Point[]>;
  columns: Array<string>[];
  frozen: ReadonlyArray<ReadonlyArray<string>>;

  // Optional: the whole field may be absent or null.
  samples: Nullable<number[][]>;

  // listMin and listMax bound the outer list; min applies to every number.
  weights: Validate<number[][], { listMin: 1; listMax: 64; min: 0 }>;
}
```

`readonly (readonly T[])[]` is accepted too. Converting a schema file to
TypeScript with [`superschematic format --to=ts`](/superschematic/reference/cli/)
writes `T[][]`.

In a JSON or YAML schema, the field's `typeRef` sets `isArrayOfArrays`
next to `isArray`:

```yaml
types:
  Drawing:
    name: Drawing
    role: EmbeddedStruct
    fields:
      - name: labels
        typeRef: { name: string, isArray: true, isArrayOfArrays: true }
        required: true
      - name: polygons
        typeRef: { name: Point, isArray: true, isArrayOfArrays: true }
```

`isArrayOfArrays` without `isArray`, or with `isMap`, fails the load. The
schema-file JSON Schema (`superschematic json-schema`) has the key.

## What each generator writes

| Target | `T[]` | `T[][]` |
| --- | --- | --- |
| Go types | `[]T` | `[][]T`. An optional field of an input type is `InputField[[][]T]`. |
| TypeScript types | `T[]` | `T[][]`, and `T[][] \| null` when optional |
| Python types (pydantic) | `List[T]` | `List[List[T]]`, and `Optional[List[List[T]]]` when optional |
| Rust types (serde) | `Vec<T>` | `Vec<Vec<T>>`, and `Option<Vec<Vec<T>>>` when optional |
| OpenAPI and MCP tool documents | `{"type": "array", "items": T}` | `{"type": "array", "items": {"type": "array", "items": T}}`. `minItems` and `maxItems` sit on the outer array; every other constraint sits on the innermost items. |
| Postgres column | native `T[]` for a scalar | `JSONB`, `NOT NULL` when required. Postgres multi-dimensional arrays must be rectangular, and lists of lists are often ragged. |
| Go ORM | native array scan and encode | the JSON codec that maps and `@jsonField` columns use. A nil inner list is stored as `[]`; a union element is decoded through the union's wrapper. |
| Go API routes | `[]T` | `[][]T` for a body argument and a response. Body decoding (`runtime/http/go/bodyargs`) applies the list rules below, and a nil inner list of a response is sent as `[]`. |
| TypeScript API server | `T[]` | `T[][]` for a body argument and a response. Body decoding applies the list rules below, and a null or missing inner list of a response is sent as `[]`. |
| SDKs | `[]T`, `T[]`, `list[T]`, `Vec<T>` | `[][]T` (Go), `T[][]` (TypeScript), `list[list[T]]` (Python), `Vec<Vec<T>>` (Rust) |

A schema without a list of lists generates exactly what it did before the
feature existed, and its IR JSON is unchanged: `isArrayOfArrays` is omitted
when false.

## Where it is accepted

- Fields of DB, API and General types. In a DB table, the element type of
  a list-of-lists column is anything but another table.
- Fields of request input types and response types.
- Operation arguments that travel in the request body: any argument of a
  `POST`, `PUT`, `PATCH` or `DELETE` operation that is not a path or query
  parameter. The SDK tool documents give it as a list-of-lists argument.
- Operation responses.

## Where it is refused

Each refusal fails the load with an error that names the field or
argument.

| Context | Error |
| --- | --- |
| A third level (`T[][][]`) | `arrays nest at most two levels (T[][]); declare a named object type for the inner list` |
| A map value (`Record<string, T[][]>`, or a list of maps of lists) | `map values cannot be arrays of arrays; declare a named object type for the value` |
| A nullable inner list (`Nullable<T[]>[]`, `(T[] \| null)[]`) | `the inner lists of an array of arrays cannot be null; write Nullable<T[][]> to make the field optional` |
| List bounds on the inner lists (`Validate<T[], { listMax: 3 }>[]`) | `list bounds of an array of arrays apply to the outer list; write Validate<T[][], { listMin, listMax }>` |
| A query parameter | `<Set>.<operation>: query parameter "<name>" cannot be an array of arrays` |
| A path parameter | `<Set>.<operation>: path parameter "<name>" cannot be an array of arrays` |
| An argument of a `GET` operation, or of an operation without a method | `<Set>.<operation>: argument "<name>" is an array of arrays, which only a request body carries; declare a POST, PUT, PATCH or DELETE method, or move it into an input type` |
| An env config field | `<Type>.<field>: env config fields cannot be arrays of arrays` |
| A relation (`hasMany`, `manyToMany` or `Relation<...>`) | `<Type>.<field>: a relation (hasMany, manyToMany or relation) cannot be an array of arrays` |
| An indexed field (`@key`, `@unique`, `@searchField`) | `<Type>.<field>: an indexed field (@key, @unique or @searchField) cannot be an array of arrays` |
| An `@index` key | `<Type>: @index key "<field>" is an array of arrays, which cannot be an index column` |
| A DB column whose element type is another table (`Table[][]`) | `<Type>.<field>: an array of arrays of table type <Table> cannot be a relation; store a list of lists of its keys or of a @jsonField type` |
| A [projection](/superschematic/reference/projections/) column | `<Type>.<field>: projection columns cannot be arrays of arrays` |
| A projection's `@column`, `@join`, row rule or `collapse` key that reads one | `<Table>.<field> is an array of arrays, which a projection cannot read` |

## List rules

The generated Go, TypeScript, Python and Rust validators, the Go,
TypeScript and Python schema runtimes and the Go, TypeScript and Rust API
servers' body arguments apply one set of rules, to `T[]` and to the outer
list of `T[][]` alike:

- **Required means present, not non-empty.** `[]` satisfies a required
  list, and so does an empty outer list. Declare non-emptiness with
  `listMin`. A value that is not a list is `type`, required or optional.
- **Bounds apply to the outer list.** `listMin` and `listMax` count the
  inner lists; the inner lists have no bounds of their own.
- **Element constraints apply to every innermost element.** A field's
  `minLength`, `maxLength`, `pattern`, `min` and `max` are checked on each
  element of a `T[]` and each innermost element of a `T[][]`.
- **An inner list is never null.** An empty inner list is valid.
- **A list element is never null,** in a required and an optional list
  alike. A project whose readers keep positional nulls in a
  `Generic.JSON[]` or `Generic.JSON[][]` relaxes this for those lists
  alone: [`go.json_list_null_elements`](/superschematic/reference/naming/#gojson_list_null_elements)
  and [`typescript.json_list_null_elements`](/superschematic/reference/naming/#typescriptjson_list_null_elements)
  `= "keep"` (#1126, #1156) keep a null element in the Go decoder and the
  TypeScript validators. A null inner list is still refused, and neither
  key changes a list of any other type.

## Error paths

A validation error names the field and both indexes:

| Payload | Path | Code | Message |
| --- | --- | --- | --- |
| A required list of lists is absent or null | `field` | `required` | `required field` |
| A list of lists, required or optional, is not a list | `field` | `type` | `expected an array` |
| An inner list is null | `field[i]` | `required` | `required field` |
| An inner value is not a list | `field[i]` | `type` | `expected an array` |
| An innermost element is null | `field[i][j]` | `required` | `required field` |
| An innermost element has the wrong JSON type, such as a number in a `string[][]` | `field[i][j]` | `type` | `expected a string`, `expected a number`, `expected a boolean` |
| An innermost element breaks its type's rule | `field[i][j]` | that rule's code, such as `enum`, `maxLength` or `min` | that rule's message |
| An innermost element of an object type is not an object | `field[i][j]` | `type` | `expected an object` |
| A nested object element has a bad field | `field[i][j].name` | that field's code | that field's message |
| The outer list is too short or too long | `field` | `listMin`, `listMax` | `must contain at least N items`, `must contain at most N items` |

A malformed scalar element, such as `not a url` in a `Network.Url[][]`,
is one `pattern` error at `field[i][j]`, as a malformed scalar field is at
`field`, and an element outside the scalar's length bounds or range is one
`minLength`, `maxLength`, `min` or `max` error
([D14](https://github.com/parable-work/superschematic/blob/e8e685a5149a8897001153fb6cca1100ac90d0c0/docs/DECISIONS.md#d14-a-failing-scalar-value-is-one-error-named-by-the-rule-it-breaks)).
An element of the wrong JSON type, such as a number in a `string[][]` or
in a list of a string scalar, is one `type` error, and the field's length,
pattern and range rules do not check it. A length counts Unicode code
points: an emoji is one character
([D14, amended](https://github.com/parable-work/superschematic/blob/e8e685a5149a8897001153fb6cca1100ac90d0c0/docs/DECISIONS.md#d14-amended-string-lengths-count-code-points)). A `Generic.JSON` element has no
wrong JSON type: an object, array, string, number or boolean is valid, and
only a null element is `required`
([D14, amended](https://github.com/parable-work/superschematic/blob/e8e685a5149a8897001153fb6cca1100ac90d0c0/docs/DECISIONS.md#d14-amended-genericjson-is-any-json-value-but-null)).

The same paths appear where each target checks a payload:

- The Go API routes answer `400` with these paths for a request body. A
  null element in a list of the operation's input type fails to decode
  (below), and the route answers `400` (`Invalid request body`) before the
  implementation runs. A body argument of an operation without an input
  type, a `T[]` and a `T[][]` alike, is read from its JSON value by
  `runtime/http/go/bodyargs`, which answers `400` with these paths: a null
  element is `required` and an element of the wrong JSON type is `type`.
- The TypeScript API server answers `400` with these paths for a body
  argument, a `T[]` and a `T[][]` alike, of a scalar, enum, object or
  `Generic.JSON` type. It reads each element as its JSON value, so a
  number in a list of strings is `type`, not the string `"5"`.
- The Go, TypeScript and Python SDKs refuse a null inner list at `name[i]`
  and an element that fails its type's validation at `name[i][j]` before
  sending the request.
- pydantic's strict parse in the generated Python types refuses an element
  of the wrong type, a bad enum element or a nested object element with a
  bad field itself, at location `(field, i, j)`, before `validate_all`
  runs.
- Decoding into a generated Go type refuses a non-list inner value, an
  element of the wrong JSON type, and a null element of a `T[]` or
  innermost element of a `T[][]` before `Validate` runs, whatever the
  element type. The error names the type, the field and the indexes:
  `decode Drawing: labels[1][0]: null element`. `json.Unmarshal` alone
  would decode the null to the element type's zero value. A null inner
  list still decodes, to a nil list, which `Validate` reports at
  `field[i]`. The SDKs and `FromJSON`, `FromMap` and `FromYAML` decode
  the same way.
- The Go ORM reads a JSON column that holds an object type through that
  type's decoder, so a null element stored in one of its lists fails the
  read. A list or list-of-lists column fails the read too, with
  `labels[0][1]: null element`; a null inner list reads as a nil list. So
  does a `Generic.JSON[]` column, stored as JSONB or as a native `JSONB[]`,
  whether its null element is SQL NULL or the JSON null token, and a
  native array column of any other element type (`UUID[]`,
  `TIMESTAMPTZ[]`, `TEXT[]` and the rest) with a SQL NULL element.
  `CreateOne`, `CreateMany`, `UpdateOne` and `UpdateMany` refuse a
  `Generic.JSON` list with a null element before they write; no other
  list's Go elements can hold a null.
- The Rust validators check the JSON value before serde decodes it, as the
  TypeScript ones do, so they report a null inner list and a null element
  as `required` at its index. serde then refuses either too, so
  `parse_<type>` never decodes one.

The known differences between the generated validators, and the vectors
every validator and runtime is tested against, are recorded in
[D12 and its amendment](https://github.com/parable-work/superschematic/blob/e8e685a5149a8897001153fb6cca1100ac90d0c0/docs/DECISIONS.md#d12-arrays-of-arrays-one-flag-two-levels).

## Reading the IR

A list of lists is one `TypeRef` with `isArray` and `isArrayOfArrays`
set; `TypeRef.ArrayDepth()` returns 0, 1 or 2. A generator of your own
renders the element type wrapped `ArrayDepth()` times. A reader that does
not know `isArrayOfArrays` sees `T[][]` as `T[]`, so a tool that stores or
reads IR learns the key before a schema it handles uses nested lists, or
refuses such a schema with `Schema.FindArrayOfArrays()`.
