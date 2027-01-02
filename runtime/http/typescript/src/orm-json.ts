/**
 * A runtime-only string comparison inside a JSON column. The symbol also
 * advertises support on the repository. Public JSON filters cannot request
 * this operator, or supply a path to a dispatcher's query.
 */
export const JSON_TEXT = Symbol.for('superschematic.orm.jsonText');
export interface JsonText {
  readonly path: readonly string[];
  readonly value: string;
}
