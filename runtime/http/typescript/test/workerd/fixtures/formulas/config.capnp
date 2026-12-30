# The formulas fixture (#1314): the formula evaluator runs the shared cases
# over its engine, which scripts/workerd-test.mjs copies beside the bundle,
# where a deploy's Worker carries it. The Worker has no compatibility flag:
# the evaluator needs none.
using Workerd = import "/workerd/workerd.capnp";

const config :Workerd.Config = (
  services = [(name = "formulas", worker = .formulas)],
);

const formulas :Workerd.Worker = (
  modules = [
    (name = "worker.js", esModule = embed "worker.js"),
    (name = "superschematic_formulas_quickjs.wasm", wasm = embed "superschematic_formulas_quickjs.wasm"),
  ],
  compatibilityDate = "2026-09-15",
);
