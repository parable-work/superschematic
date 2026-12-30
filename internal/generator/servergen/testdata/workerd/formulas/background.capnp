# A job, a worker and a behavior worker over a table that gives a Formulas
# field its source, under workerd on D1 (#1314): the job's scheduled.ts and
# the two workers' drain.ts, each bundled by its generated bundle.ts into a
# directory named after its deployable, with the bindings the cloudflare
# target gives its version, over workerd's own D1 as in d1.capnp. The tester
# (background.js) fires each as its Cron Trigger does and reads the tickets
# they wrote. TestFormulasWorkersBackgroundSettlesOnD1 copies the bundles,
# create.sql and background.js beside this file and runs `workerd test`.
using Workerd = import "/workerd/workerd.capnp";

const config :Workerd.Config = (
  services = [
    (name = "d1-storage", disk = (path = "d1", writable = true)),
    (name = "d1", worker = .d1Worker),
    (name = "recount", worker = .recountWorker),
    (name = "take-in", worker = .takeInWorker),
    (name = "ticket-timers", worker = .ticketTimersWorker),
    (name = "tester", worker = .testerWorker),
  ],
);

const d1Worker :Workerd.Worker = (
  modules = [(name = "d1.js", bundled = "/workerd/d1.js")],
  durableObjectNamespaces = [(className = "D1Database", uniqueKey = "D1Database", enableSql = true)],
  durableObjectStorage = (localDisk = "d1-storage"),
  bindings = [(name = "DATABASE", durableObjectNamespace = "D1Database")],
  compatibilityDate = "2026-01-01",
);

const recountWorker :Workerd.Worker = (
  modules = [
    (name = "main.js", esModule = embed "fixture-timers-api-recount/main.js"),
    (name = "superscalar_wasm_bg.wasm", wasm = embed "fixture-timers-api-recount/superscalar_wasm_bg.wasm"),
    (name = "superschematic_rules_wasm.wasm", wasm = embed "fixture-timers-api-recount/superschematic_rules_wasm.wasm"),
    (name = "superschematic_formulas_quickjs.wasm", wasm = embed "fixture-timers-api-recount/superschematic_formulas_quickjs.wasm"),
  ],
  bindings = [
    (name = "FIXTURE_TIMERS_DB_DATABASE", wrapped = (moduleName = "cloudflare-internal:d1-api", innerBindings = [(name = "fetcher", service = (name = "d1", props = (json = "{\"database\":\"tickets\"}")))])),
    (name = "FIXTURE_TIMERS_DB_DATABASE_D1_BINDING", text = "FIXTURE_TIMERS_DB_DATABASE"),
    (name = "FIXTURE_TIMERS_DB_DATABASE_D1_DATABASE", text = "0b0c4d4e-8f9a-4b1c-9d2e-3f4a5b6c7d8e"),
  ],
  compatibilityDate = "2026-09-15",
  compatibilityFlags = ["nodejs_als"],
);

const takeInWorker :Workerd.Worker = (
  modules = [
    (name = "main.js", esModule = embed "fixture-timers-api-take-in/main.js"),
    (name = "superscalar_wasm_bg.wasm", wasm = embed "fixture-timers-api-take-in/superscalar_wasm_bg.wasm"),
    (name = "superschematic_rules_wasm.wasm", wasm = embed "fixture-timers-api-take-in/superschematic_rules_wasm.wasm"),
    (name = "superschematic_formulas_quickjs.wasm", wasm = embed "fixture-timers-api-take-in/superschematic_formulas_quickjs.wasm"),
  ],
  bindings = [
    (name = "FIXTURE_TIMERS_DB_DATABASE", wrapped = (moduleName = "cloudflare-internal:d1-api", innerBindings = [(name = "fetcher", service = (name = "d1", props = (json = "{\"database\":\"tickets\"}")))])),
    (name = "FIXTURE_TIMERS_DB_DATABASE_D1_BINDING", text = "FIXTURE_TIMERS_DB_DATABASE"),
    (name = "FIXTURE_TIMERS_DB_DATABASE_D1_DATABASE", text = "0b0c4d4e-8f9a-4b1c-9d2e-3f4a5b6c7d8e"),
    (name = "WORKER_CONCURRENCY", text = "2"),
    (name = "WORKER_DRAIN_SECONDS", text = "1"),
  ],
  compatibilityDate = "2026-09-15",
  compatibilityFlags = ["nodejs_als"],
);

const ticketTimersWorker :Workerd.Worker = (
  modules = [
    (name = "main.js", esModule = embed "fixture-timers-api-ticket-timers/main.js"),
    (name = "superscalar_wasm_bg.wasm", wasm = embed "fixture-timers-api-ticket-timers/superscalar_wasm_bg.wasm"),
    (name = "superschematic_rules_wasm.wasm", wasm = embed "fixture-timers-api-ticket-timers/superschematic_rules_wasm.wasm"),
    (name = "superschematic_formulas_quickjs.wasm", wasm = embed "fixture-timers-api-ticket-timers/superschematic_formulas_quickjs.wasm"),
  ],
  bindings = [
    (name = "FIXTURE_TIMERS_DB_DATABASE", wrapped = (moduleName = "cloudflare-internal:d1-api", innerBindings = [(name = "fetcher", service = (name = "d1", props = (json = "{\"database\":\"tickets\"}")))])),
    (name = "FIXTURE_TIMERS_DB_DATABASE_D1_BINDING", text = "FIXTURE_TIMERS_DB_DATABASE"),
    (name = "FIXTURE_TIMERS_DB_DATABASE_D1_DATABASE", text = "0b0c4d4e-8f9a-4b1c-9d2e-3f4a5b6c7d8e"),
    (name = "WORKER_CONCURRENCY", text = "2"),
    (name = "WORKER_DRAIN_SECONDS", text = "1"),
  ],
  compatibilityDate = "2026-09-15",
  compatibilityFlags = ["nodejs_als"],
);

const testerWorker :Workerd.Worker = (
  modules = [
    (name = "background.js", esModule = embed "background.js"),
    (name = "create.sql", text = embed "create.sql"),
  ],
  bindings = [
    (name = "DB", wrapped = (moduleName = "cloudflare-internal:d1-api", innerBindings = [(name = "fetcher", service = (name = "d1", props = (json = "{\"database\":\"tickets\"}")))])),
    (name = "RECOUNT", service = "recount"),
    (name = "TAKE_IN", service = "take-in"),
    (name = "TICKET_TIMERS", service = "ticket-timers"),
  ],
  compatibilityDate = "2026-09-15",
);
