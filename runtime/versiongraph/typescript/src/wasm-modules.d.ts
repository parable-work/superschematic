// Static WebAssembly module imports as bundled for Cloudflare Workers (workerd).
declare module "*.wasm" {
  const module: WebAssembly.Module;
  export default module;
}
