// Verifies the workerd export conditions of @superschematic/versiongraph (D138, #592):
// Bun.build with the workerd condition selects dist/workerd.js, dist/workerd-engine.js
// and dist/workerd-facade.js, keeps only ./superschematic_versiongraph.wasm as an
// external import, emits zero node: imports in the metafile, and instantiates the core
// synchronously and asynchronously (including facade orderKeys) from the statically
// imported WebAssembly.Module.
import { expect, spyOn, test } from "bun:test";
import { mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { WASM_FILE } from "../dist/workerd.js";

const pkgDir = resolve(dirname(fileURLToPath(import.meta.url)), "..");

test("workerd exports bundle without node: imports and default init/initSync/facade to the wasm module", async () => {
  const workDir = mkdtempSync(join(tmpdir(), "versiongraph-workerd-"));
  try {
    const outDir = join(workDir, "out");
    mkdirSync(join(workDir, "node_modules", "@superschematic"), { recursive: true });
    symlinkSync(pkgDir, join(workDir, "node_modules", "@superschematic", "versiongraph"));
    writeFileSync(
      join(workDir, "entry.ts"),
      [
        "export { init, initSync, VersionGraphError, WASM_FILE } from '@superschematic/versiongraph';",
        "export { Engine, VersionGraphError as EngineError } from '@superschematic/versiongraph/engine';",
        "export { orderKeys, VersionGraphFacade, VersionGraphError as FacadeError } from '@superschematic/versiongraph/facade';",
        "export { pgPool } from '@superschematic/versiongraph/postgres';",
      ].join("\n") + "\n",
    );

    const result = await Bun.build({
      entrypoints: [join(workDir, "entry.ts")],
      outdir: outDir,
      naming: { entry: "main.[ext]" },
      target: "browser",
      format: "esm",
      conditions: ["workerd", "worker", "browser"],
      minify: true,
      sourcemap: "linked",
      external: ["cloudflare:*", "*.wasm", "node:*"],
      metafile: true,
    });
    expect(result.success).toBe(true);
    expect(readdirSync(outDir).sort()).toEqual(["main.js", "main.js.map"]);

    // Check the input graph before tree shaking: even a re-export through
    // the Node entry would otherwise disappear from the final bundle.
    const inputs = Object.keys(result.metafile?.inputs ?? {});
    for (const entry of ["workerd", "workerd-engine", "workerd-facade"]) {
      expect(inputs.some((path) => path.endsWith("dist/" + entry + ".js"))).toBe(true);
    }
    expect(inputs.some((path) => path.endsWith("dist/index.js"))).toBe(false);
    const allImports = Object.values(result.metafile?.inputs ?? {}).flatMap((input) => input.imports ?? []);
    const externalPaths = allImports.filter((imp) => imp.external).map((imp) => imp.path);
    expect(externalPaths).toEqual([`./${WASM_FILE}`]);
    expect(allImports.some((imp) => imp.path.startsWith("node:"))).toBe(false);

    const main = readFileSync(join(outDir, "main.js"), "utf8");
    expect(main).toContain(`./${WASM_FILE}`);
    expect(main).not.toContain("node:fs");

    // Simulate workerd supplying the compiled WebAssembly.Module for the
    // static ./superschematic_versiongraph.wasm import and execute initSync(),
    // init(), and facade orderKeys() with no source argument.
    const wasmPath = join(pkgDir, "dist", WASM_FILE);
    const stubPath = join(outDir, "wasm-stub.mjs");
    writeFileSync(
      stubPath,
      `import { readFileSync } from 'node:fs';\nexport default new WebAssembly.Module(readFileSync(${JSON.stringify(wasmPath)}));\n`,
    );
    const runnablePath = join(outDir, "runnable.mjs");
    writeFileSync(runnablePath, main.replaceAll(`./${WASM_FILE}`, "./wasm-stub.mjs"));

    const bundled = (await import(runnablePath)) as typeof import("../dist/workerd.js") &
      Pick<typeof import("../dist/workerd-engine.js"), "Engine"> &
      Pick<typeof import("../dist/workerd-facade.js"), "orderKeys" | "VersionGraphFacade"> & {
        EngineError: typeof import("../dist/workerd.js").VersionGraphError;
        FacadeError: typeof import("../dist/workerd.js").VersionGraphError;
      };
    expect(bundled.EngineError).toBe(bundled.VersionGraphError);
    expect(bundled.FacadeError).toBe(bundled.VersionGraphError);
    const descriptor = readFileSync(new URL("../../testdata/fixture/recipe.json", import.meta.url), "utf8");
    const storage = { transact: () => Promise.reject(new Error("no database")) };
    const engine = await bundled.Engine.create(descriptor, storage);
    expect(engine.withStorage(storage).withWalkCeiling(1)).toBeInstanceOf(bundled.Engine);
    const facade = new bundled.VersionGraphFacade(
      { descriptor: JSON.parse(descriptor), schemaEpoch: 1, snapshotEvery: 3, historyActorSetting: "", kinds: {} },
      storage,
    );
    const syncKeys = bundled.initSync().orderKeys({ before: null, after: null, count: 3 }).keys;
    const asyncKeys = (await bundled.init()).orderKeys({ before: null, after: null, count: 3 }).keys;
    expect(syncKeys).toHaveLength(3);
    expect(asyncKeys).toEqual(syncKeys);

    // The facade and the free function share one lazy load. A rejected
    // load must not poison the next request in the Worker.
    const instantiate = spyOn(WebAssembly, "instantiate").mockRejectedValueOnce(new Error("load failed"));
    try {
      await expect(bundled.orderKeys(null, null, 3)).rejects.toThrow("load failed");
      const keys = await Promise.all([facade.orderKeys(null, null, 3), bundled.orderKeys(null, null, 3)]);
      expect(keys).toEqual([syncKeys, syncKeys]);
      expect(instantiate).toHaveBeenCalledTimes(2);
    } finally {
      instantiate.mockRestore();
    }
  } finally {
    rmSync(workDir, { recursive: true, force: true });
  }
});
