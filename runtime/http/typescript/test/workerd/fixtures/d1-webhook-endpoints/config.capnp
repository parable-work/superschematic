# The webhook endpoints' routes in a Worker over D1 (#821): the runtime's
# WebhookEndpoints and event store over a stand-in of D1, a Durable Object on
# workerd's SQLite storage, which runs no BEGIN, as D1 runs none. nodejs_als
# gives node:async_hooks, as a deploy's Worker has it.
using Workerd = import "/workerd/workerd.capnp";

const config :Workerd.Config = (
  services = [
    (name = "endpoints", worker = .endpoints),
    # The object's SQLite file, in the directory the harness runs workerd in,
    # its out/d1-webhook-endpoints/, which each run empties.
    (name = "storage", disk = (path = ".", writable = true)),
  ],
);

const endpoints :Workerd.Worker = (
  modules = [
    (name = "worker.js", esModule = embed "worker.js"),
    (name = "superscalar_wasm_bg.wasm", wasm = embed "superscalar_wasm_bg.wasm"),
  ],
  durableObjectNamespaces = [(className = "Database", uniqueKey = "d1-webhook-endpoints", enableSql = true)],
  durableObjectStorage = (localDisk = "storage"),
  bindings = [(name = "DATABASE", durableObjectNamespace = "Database")],
  compatibilityDate = "2026-09-15",
  compatibilityFlags = ["nodejs_als"],
);
