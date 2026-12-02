# The D1 identity fixture (D92, #670): one Worker, whose test handler runs
# d1IdentityStore, IdentityService and Hono identity routes over a stand-in
# of D1 (a Durable Object on workerd's SQLite storage that rejects BEGIN and
# runs batch() atomically). At CompatibilityDate (2026-09-15 >= NodeModulesDate)
# workerd supplies node:crypto and node:net beside nodejs_als, while
# password.ts hashes with its portable argon2id.
using Workerd = import "/workerd/workerd.capnp";

const config :Workerd.Config = (
  services = [
    (name = "identity", worker = .identity),
    (name = "storage", disk = (path = ".", writable = true)),
  ],
);

const identity :Workerd.Worker = (
  modules = [
    (name = "worker.js", esModule = embed "worker.js"),
    (name = "superscalar_wasm_bg.wasm", wasm = embed "superscalar_wasm_bg.wasm"),
  ],
  durableObjectNamespaces = [(className = "Database", uniqueKey = "d1-identity-db", enableSql = true)],
  durableObjectStorage = (localDisk = "storage"),
  bindings = [(name = "DATABASE", durableObjectNamespace = "Database")],
  compatibilityDate = "2026-09-15",
  compatibilityFlags = ["nodejs_als"],
);
