# fixture-formulas-api's server under workerd on D1 (#1314): a Worker runs
# the bundle its generated bundle.ts writes from fetch.ts, main.js beside
# superscalar's module, the behaviors' core's and the formula evaluator's
# engine, with the bindings the cloudflare target gives its version: the
# database's d1 binding, named after its field, and its two plain_text
# variables. The d1 binding is workerd's own D1 (the d1 Worker, which stack
# dev's workerd runtime serves too), whose database is a SQLite file under
# d1/. The Worker tables (tables.js) gives it the tables of the build's
# create.sql. TestFormulasWorkersServerSettlesOnD1 copies the bundle,
# create.sql and tables.js beside this file, runs `workerd test` once for
# the tables and then `workerd serve`, and calls the server over HTTP.
using Workerd = import "/workerd/workerd.capnp";

const config :Workerd.Config = (
  services = [
    (name = "d1-storage", disk = (path = "d1", writable = true)),
    (name = "d1", worker = .d1Worker),
    (name = "server", worker = .serverWorker),
    (name = "tables", worker = .tablesWorker),
  ],
  sockets = [(name = "http", address = "127.0.0.1:0", http = (), service = "server")],
);

const d1Worker :Workerd.Worker = (
  modules = [(name = "d1.js", bundled = "/workerd/d1.js")],
  durableObjectNamespaces = [(className = "D1Database", uniqueKey = "D1Database", enableSql = true)],
  durableObjectStorage = (localDisk = "d1-storage"),
  bindings = [(name = "DATABASE", durableObjectNamespace = "D1Database")],
  compatibilityDate = "2026-01-01",
);

const serverWorker :Workerd.Worker = (
  modules = [
    (name = "main.js", esModule = embed "main.js"),
    (name = "superscalar_wasm_bg.wasm", wasm = embed "superscalar_wasm_bg.wasm"),
    (name = "superschematic_rules_wasm.wasm", wasm = embed "superschematic_rules_wasm.wasm"),
    (name = "superschematic_formulas_quickjs.wasm", wasm = embed "superschematic_formulas_quickjs.wasm"),
  ],
  bindings = [
    (name = "FIXTURE_FORMULAS_DB_DATABASE", wrapped = (moduleName = "cloudflare-internal:d1-api", innerBindings = [(name = "fetcher", service = (name = "d1", props = (json = "{\"database\":\"formulas\"}")))])),
    (name = "FIXTURE_FORMULAS_DB_DATABASE_D1_BINDING", text = "FIXTURE_FORMULAS_DB_DATABASE"),
    (name = "FIXTURE_FORMULAS_DB_DATABASE_D1_DATABASE", text = "0b0c4d4e-8f9a-4b1c-9d2e-3f4a5b6c7d8e"),
  ],
  compatibilityDate = "2026-09-15",
  compatibilityFlags = ["nodejs_als"],
);

const tablesWorker :Workerd.Worker = (
  modules = [
    (name = "tables.js", esModule = embed "tables.js"),
    (name = "create.sql", text = embed "create.sql"),
  ],
  bindings = [
    (name = "DB", wrapped = (moduleName = "cloudflare-internal:d1-api", innerBindings = [(name = "fetcher", service = (name = "d1", props = (json = "{\"database\":\"formulas\"}")))])),
  ],
  compatibilityDate = "2026-09-15",
);
