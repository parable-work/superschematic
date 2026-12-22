# extensions/oidc

The official OpenID Connect / OAuth 2.1 `AuthProvider` (#1195, #1199).
`auth_provider = "oidc"` in `superschematic.toml` selects it, and
`[extension.oidc]` configures it; unknown keys are refused. The guide is
[OpenID Connect sign-in](https://parable-work.github.io/superschematic/guides/oidc/).

It registers:

- the `oidc` auth provider, whose `Analyze` turns the identity runtime
  off unless `users` is `"login"`, which keeps each person the issuer
  signs in as a row of the `User` table, or `"directory"`, whose rows the
  issuer's directory creates (#1323); and which writes `auth-provider.ts`
  into each generated TypeScript API package and `src/auth_provider.rs` into each Rust crate, over the
  HTTP runtimes' `oidc` and `perceptions` modules
  (`@superschematic/http-runtime/oidc`,
  `superschematic_http_runtime::oidc`);
- Go template snippets that delegate to the Go runtime's `session`
  package, so a Go API package still compiles; the Go runtime verifies no
  OIDC token;
- an OpenAPI hook adding the `OidcBearer` and `OpenIDConnect` security
  schemes when the provider is selected.

| File | What it holds |
| --- | --- |
| `config.go` | `[extension.oidc]` decoding and defaults |
| `extension.go` | registration |
| `provider.go` | the provider, the TypeScript and Rust files, and the OpenAPI hook |
| `templates/auth_snippets.tmpl` | the Go snippets |
| `testdata/people-*` | the services whose TypeScript and Rust servers the tests run with `users = "login"` |
| `testdata/directory/people-*` | the same with teams, run with `users = "directory"` |

```sh
go -C extensions/oidc test ./...
```
