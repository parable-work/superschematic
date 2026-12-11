# extensions/lake

The official live data lake generator (#1200). For each DB service it is
enabled on, by `[extension.lake]` in `superschematic.toml` or the
service's `outputs.lake`, it writes `<output-root>/lake/<service>/`:
`manifest.json`, the table and column manifest; `lake.ts`, a Hono app
over `@superschematic/http-runtime/lake`; and `lake.rs`, an Axum router
over `superschematic_http_runtime::lake`. They serve
`GET /.well-known/superschematic-lake` and `POST /_lake/query` behind a
reader Bearer token. The guide is
[Live data lake](https://parable-work.github.io/superschematic/guides/lake/).

| File | What it holds |
| --- | --- |
| `config.go` | `[extension.lake]` decoding and defaults |
| `extension.go` | registration |
| `generator.go` | `outputs.lake`, the manifest built from the IR, and the TypeScript and Rust files |

```sh
go -C extensions/lake test ./...
```
