// Bind Engine.create to the entry's wasm loader. Keep the concrete
// constructor so copies made by EngineBase retain the entry's class.
import type { Descriptor } from "./contract.js";
import type { VersionGraph } from "./core.js";
import type { EngineBase, EngineOptions } from "./engine-core.js";
import type { Storage } from "./storage.js";

export function engineFactory<E extends EngineBase>(
  Engine: new (...args: ConstructorParameters<typeof EngineBase>) => E,
  init: () => Promise<VersionGraph>,
) {
  return async function create(descriptor: string | Descriptor, storage: Storage, options: EngineOptions = {}): Promise<E> {
    const core = options.core ?? (await init());
    return new Engine(core, descriptor, storage, options);
  };
}
