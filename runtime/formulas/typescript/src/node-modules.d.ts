// What ./node takes of Node, declared here because the package is checked
// with no Node types (tsconfig.json): the rest of it runs on Workers.
declare module 'node:fs/promises' {
  export function readFile(path: string): Promise<Uint8Array<ArrayBuffer>>;
}
declare module 'node:module' {
  export function createRequire(from: string): { resolve(specifier: string): string };
}
