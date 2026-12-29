# fixture-formulas-api's server under workerd on Postgres through
# Hyperdrive (#1314): d1.capnp's Worker, with the hyperdrive binding and the
# variables the cloudflare target gives a version whose database is
# Postgres. workerd's hyperdrive binding is Hyperdrive's local form, as in
# ledger.capnp. TestFormulasWorkersServerSettlesOnPostgres fills in the
# database, copies the bundle beside this file and runs `workerd serve`.
using Workerd = import "/workerd/workerd.capnp";

const config :Workerd.Config = (
  services = [
    (name = "postgres", external = (address = "$PG_ADDRESS", tcp = ())),
    (name = "server", worker = .serverWorker),
  ],
  sockets = [(name = "http", address = "127.0.0.1:0", http = (), service = "server")],
);

const serverWorker :Workerd.Worker = (
  modules = [
    (name = "main.js", esModule = embed "main.js"),
    (name = "superscalar_wasm_bg.wasm", wasm = embed "superscalar_wasm_bg.wasm"),
    (name = "superschematic_rules_wasm.wasm", wasm = embed "superschematic_rules_wasm.wasm"),
    (name = "superschematic_formulas_quickjs.wasm", wasm = embed "superschematic_formulas_quickjs.wasm"),
  ],
  bindings = [
    (name = "FIXTURE_FORMULAS_DB_DATABASE", hyperdrive = (designator = "postgres", database = "$PG_DATABASE", user = "$PG_USER", password = "$PG_PASSWORD", scheme = "postgresql")),
    (name = "FIXTURE_FORMULAS_DB_DATABASE_HYPERDRIVE_BINDING", text = "FIXTURE_FORMULAS_DB_DATABASE"),
    (name = "FIXTURE_FORMULAS_DB_DATABASE_HYPERDRIVE_CONFIG", text = "a76a99bc342644deb02c38d66082262a"),
  ],
  compatibilityDate = "2026-09-15",
  compatibilityFlags = ["nodejs_als"],
);
