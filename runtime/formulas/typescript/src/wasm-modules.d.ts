// What ./workerd imports the engine as: a module workerd compiled, which a
// bundle keeps external.
declare module '*.wasm' {
  const module: WebAssembly.Module;
  export default module;
}
