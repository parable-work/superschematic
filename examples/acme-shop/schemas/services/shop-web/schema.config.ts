import { ShopApi } from "@acme/shop-api";
import { ShopStock } from "@acme/shop-stock";
import { defineConfig, SchemaKind } from "@superschematic/schema-config";

// The shop's static site: its code at web/shop-web lists shop-api's
// products and shop-stock's stock from the browser, live. It builds with
// its package's build script into dist, and serves index.html for a path
// that names no file. Under stack dev its dev script runs Bun's dev server,
// which reloads the page on an edit, behind a proxy that serves shop-api
// and shop-stock under /api/shop-api and /api/shop-stock on the site's
// origin (D82).
export default defineConfig({
  name: "shop-web",
  kind: SchemaKind.Site,
  calls: [ShopApi, ShopStock],
  site: { build: "build", output: "dist", fallback: "index.html", dev: { command: "dev" } }
});
