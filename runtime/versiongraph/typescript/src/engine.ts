// Node/Bun/browser entry for @superschematic/versiongraph/engine.

import { EngineBase } from "./engine-core.js";
import { engineFactory } from "./engine-entry.js";
import { init } from "./index.js";

export * from "./engine-core.js";

/** Runs one graph's operations over asynchronous storage. */
export class Engine extends EngineBase {
  /** Uses the entry's wasm build unless options.core is already instantiated. */
  static create = engineFactory(Engine, init);
}
