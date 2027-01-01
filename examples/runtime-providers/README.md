# runtime-providers

A notes app whose environments configure its runtime providers (D159): a
channel adapter for SMS, a credential broker, a sandbox for agent runs, a
model provider and a file processor. Each provider is a package of its own
under `providers/`, which declares in its `package.json` the interface it
implements. The core names none of them, and the app's code names none
either: an environment's config picks each one. The
[Runtime providers](https://parable-work.github.io/superschematic/guides/runtime-providers/)
guide covers them in full.

| Path | What it is |
|---|---|
| `providers/sms-relay-a` | A channel adapter for an SMS relay that takes JSON with a Bearer token and posts back signed delivery statuses and replies; it fetches a text's photos and reads STOP and START (D157) |
| `providers/sms-relay-b` | A second SMS channel adapter, for a relay of another shape: form posts under an account with basic authentication, send-only |
| `providers/mail-relay` | A channel adapter for a mail relay that takes JSON with a Bearer token; `examples/notifications` sends email and password reset codes through it (D153), and `examples/parties` reads the mail it received, with its SPF, DKIM and DMARC results, threading headers and attachments (D157) |
| `providers/chat-bridge` | A channel adapter for a messaging network whose inbound side is a bridge that connects outward: the app sends through the network's API, and the bridge (`runBridge`) relays what the network received to the app's inbound route with a key that can only relay messages, its slot's `CALLER_KEY` (D157, #744) |
| `providers/vault-broker` | A credential provider over a password manager's service API: items named by secret reference, `vault://<vault>/<item>/<field>`, scoped to the vaults its config names |
| `providers/local-sandbox` | A sandbox provider that runs each run's instance as a local process: a stub, not an isolation boundary |
| `providers/stub-model` | A model provider whose answers follow from the turn |
| `providers/text-preview` | A file processor with no dependency: the text of plain text and Markdown with an SVG preview, and a thumbnail of a greyscale PGM image |
| `providers/image-media` | Reference image `FileProcessor` (TypeScript and Go, #933) with a pre-decode dimension cap, EXIF stripping, orientation baking, BlurHash and bounded thumbnails. For `stripExif`, the TypeScript processor handles PNG and JPEG. GIF, WebP and oriented JPEGs it cannot decode require another sanitizer. |
| `providers/push-wake-stub` | A channel adapter for mobile push in wake mode (#932) that sends nothing and records each opaque wake in memory; its `INVALID_TOKENS` setting names device handles to answer as unregistered, so a notifier's device revocation and fallthrough run locally |
| `providers/blind-push-gateway` | A push channel adapter in wake mode (#932) for a stateless push gateway: it posts only the device handle, platform, wake id and priority to `/v1/wake` with a bearer token, and reads `410 Gone` as a dead device |
| `providers/k8s-remote-launcher` | A `RemoteAgentLauncher` for Kubernetes (#930) with no back channel: digest-pinned images, an immutable Secret per attempt, no service account token, a deadline of the run's lifetime, and one Job per agent under concurrent launches; it ships an in-memory `KubeClient`, which its test runs over |
| `rust/*` | Most of the providers in Rust too, a crate each: the SMS relays, the chat bridge, the vault broker, the sandbox, the model stub, the file processors and the push adapters; `rust/image-media` is the reference image `FileProcessor` (#933) over the `image` crate: EXIF orientation baking and stripping, BlurHash, and WebP/JPEG/PNG thumbnails |
| `schemas/services/notes-db` | DB: notes, which raise `note.changed`, and the notifier's tables (D153), so every environment that runs notes-api needs a channel adapter |
| `schemas/services/notes-api` | API over notes-db. Its config lists six of the packages under `providers`, and `NotesApiConfig` names five slots with `@providers`: `SMS`, `VAULT`, `RUNNER`, `MODEL` and `PREVIEWS`, each with the settings fields after it |
| `schemas/services/notes-stack` | The stack: `Dev`, on this machine, sends SMS through sms-relay-a and names every slot; `Cloudflare` sends through sms-relay-b and names no vault, sandbox or model |
| `src/app.ts` | The server's wiring: `notesProviders`, which reads the providers a loaded config names with `providersFrom`, and `sendNotice` and `receiveReplies`, which send through and read from whichever adapter `SMS` names |
| `test/providers.test.ts` | Each provider against a stub service behind a fetch the test gives: the same notice through either relay with only the config changed, signed replies read as the adapter's own principal, the broker's list and a browser fill with no value in any log or record, a sandbox run and a cancel, a tool call, and text and previews from `fixtures/` |
| `test/image-media.test.ts`, `test/k8s-remote-launcher.test.ts` | The image processor over fixture images it makes, and the Kubernetes launcher over its in-memory client |
| `test/injection.typecheck.ts` | What the credential types hold, which tsc checks: an `Injection` has no value to read, and no object literal passes for one |
| `typescript/notes-api` | notes-api's implementation, where the naming file's `[implementation_paths]` puts it: the scaffold the stack's build writes when it is missing, committed so the build writes nothing into the example. Its one route is a `@tableOperation`, which the build serves, so it implements no method |
| `providers/*/provider.go` | Each provider but mail-relay in Go too (D184): a Go module beside the TypeScript package, whose `Definition()` a Go server links; `package.json` declares the provider for both, and each module's test holds it to the Go code |

## What it shows

- **Swapping is config.** `sendNotice` is one function. Dev's env names
  `SMS: "sms-relay-a"` and its URL; Cloudflare's names
  `SMS: "sms-relay-b"`, its URL and its account. Nothing else changes, in
  the stack or in the code.
- **The build checks each package.** `superschematic build` of the stack
  reads each provider's manifest, checks it against its interface's
  contract, and writes each environment's providers into its
  `environment.json`. It refuses an environment whose slot names a
  provider the API does not list, one of another interface, or one whose
  settings are unbound; and one that leaves `SMS` unset, since notes-db
  raises events, which the core's notifications feature sends through a
  channel adapter (D153).
- **A credential reaches only the runner.** The broker lists titles and
  sites, and resolves an item into an `Injection` that only the runner
  opens. The run record keeps the reference and the time.
- **A provider acts as itself.** Every call into a provider runs within
  its principal, `extension:<name>`, with the narrow role its package
  declares: sms-relay-a's is `messages.relay`.

## Use a real service

The packages here run with no account: the sandbox runs a local process,
the model is a stub, and the tests put a stand-in behind every other
provider's HTTP client. An app that wants a container runtime, a model
API, or a channel of another shape writes a provider package for it,
starting from the package here of the same interface, which serves as its
skeleton. The runtime providers guide's
[Set up your own provider](https://parable-work.github.io/superschematic/guides/runtime-providers/#set-up-your-own-provider)
gives the steps for each interface, in TypeScript, Go and Rust: the
members and what each must do, the manifest, the API's providers, its
settings and secrets per environment, swapping it for the stub in one
environment alone, and its tests.

## Run it

From the repository root, after `make setup`:

```sh
examples/runtime-providers/scripts/check.sh
```

It builds the HTTP runtime, links it into `node_modules`, type-checks the
example and its providers, runs the test on Node.js and on Bun, and vets
and tests the providers' Go modules. `TestGoProvidersEndToEnd`
(`internal/generator`) serves the Go modules from a generated Go server. The
stack builds with the installed binary:

```sh
cd examples/runtime-providers
superschematic build schemas/services/notes-stack --out /tmp/notes-out
```

`TestRuntimeProvidersExampleStack` and
`TestRuntimeProvidersExampleRefusals` (`cmd/superschematic`) build it in
CI with the installed binary, whose core registers notifications (D153)
as the feature that needs a channel adapter.
