const noopClassDecorator: ClassDecorator = () => {};

/**
 * The tables an API's importers keep (#820):
 * - `"runs"`: one row an import, with who started it and how far it is.
 * - `"lines"`: one row a settled line, with the row it made or changed, or why it was refused.
 * - `"work"`: the `@queue` whose messages each name a part of an import to settle.
 */
export type ImportsPart = "runs" | "lines" | "work";

/**
 * Marks a DB class as one of the tables importers keep (`@imports("runs")`, `@imports("lines")` or
 * `@queue() @imports("work")`). The compiler fills each part's fields and indexes. One set of them
 * serves every `@importer` over the database.
 */
export function imports(_part: ImportsPart): ClassDecorator {
  return noopClassDecorator;
}
