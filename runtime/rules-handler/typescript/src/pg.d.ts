// The part of pg that ./postgres calls, declared here as src/bun-sqlite.d.ts
// declares bun:sqlite's, so the package compiles without Node's types,
// which @types/pg brings. tsc emits no copy of this file, and no public
// declaration of the package names these types.
declare module 'pg' {
  export interface QueryResult {
    rows: Record<string, unknown>[];
    rowCount: number | null;
  }

  export class Client {
    constructor(config?: string | { connectionString?: string });
    connect(): Promise<void>;
    query(text: string, values?: unknown[]): Promise<QueryResult>;
    end(): Promise<void>;
    on(event: 'error', listener: (error: Error) => void): this;
  }

  const pg: { Client: typeof Client };
  export default pg;
}
