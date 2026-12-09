# Local patch of `loro-internal` 1.20.0 (loro-dev/loro#1223)

`superschematic-rules-wasm` compiles to pure hostless `wasm32-unknown-unknown`
(`WebAssembly.Module.imports(module) === []`, enforced by
`runtime/rules/typescript/test/load.test.ts` and `workerd.test.ts`).

Upstream `loro-internal 1.20.0` unconditionally declares `wasm-bindgen` and
`getrandom/js` on `wasm32-unknown-unknown` and calls `Date.now()` via
`#[wasm_bindgen]`. This patch makes three minimal changes:

1. `Cargo.toml`: Move `getrandom` to non-hostless targets, disable `rand`'s
   default `getrandom` feature, and remove the unconditional `wasm32`
   `getrandom/js` + `wasm-bindgen` entries (leaving them gated on `feature = "wasm"`).
2. `src/configure.rs`: On hostless `wasm32` (`not(feature = "wasm")`), fill
   `DefaultRandom` from an atomic counter (the pure core always sets explicit
   deterministic peer IDs via `set_peer_id`).
3. `src/change.rs`: Gate `#[wasm_bindgen(js_namespace = Date)] now()` behind
   `feature = "wasm"` and return `0.0` when `not(feature = "wasm")` (the pure
   core never reads a wall clock; timestamps come from commands).

Remove this directory and the `[patch.crates-io]` entry in
`runtime/engine/rust/Cargo.toml` once upstream `loro-dev/loro#1223` ships.
