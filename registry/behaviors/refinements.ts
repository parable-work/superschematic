// Shared refinements for the JSON Schemas derived from behavior classes.
import type { Integer, JsonSchema } from "@superschematic/db";

/** A nonempty string. */
export type Named = JsonSchema<string, { minLength: 1 }>;

/** A state's name, as a config writes it. */
export type StateName = JsonSchema<string, { pattern: "^[A-Za-z][A-Za-z0-9_-]*$"; maxLength: 64 }>;

/** A row's key as text. */
export type RowId = JsonSchema<string, { minLength: 1; maxLength: 256 }>;

/** The number of entries requested in a page of up to 500. */
export type PageLimit = JsonSchema<Integer, { minimum: 1; maximum: 500 }>;

/** The name of a schema or table. */
export type SchemaName = JsonSchema<string, { pattern: "^[A-Za-z][A-Za-z0-9_-]{0,127}$" }>;

/** A lower camel case name such as a meter or rollup. */
export type MemberName = JsonSchema<string, { pattern: "^[a-z][A-Za-z0-9]{0,63}$" }>;

/** A relation field that links two tables. */
export type LinkName = MemberName;
