import { DeskApi } from "@desk/desk-api";
import { defineConfig, SchemaKind } from "@superschematic/schema-config";

// The desk's site, a React app on Vite in web/desk-web.
export default defineConfig({
  name: "desk-web",
  kind: SchemaKind.Site,
  // The site gets a typed client of each API it calls (config.generated.ts).
  calls: [DeskApi],
  site: {
    build: "build",
    output: "dist",
    // A path that names no file answers the page, so a view has an address.
    fallback: "index.html",
    // `stack dev` runs `bun run dev`, Vite with hot reload, in place of a build.
    dev: { command: "dev" }
  }
});
