---
title: Cryptographic keypair auth (keyauth)
description: Authenticate API requests with per-request Ed25519 or BIP-340 Schnorr signatures, immutable agent owner pinning, and stateless federated identity vouchers.
sidebar:
  order: 4.6
---

The official `keyauth` extension (`extensions/keyauth`) replaces bearer session
cookies with per-request cryptographic signing (`Authorization: KeySig v1, ...`)
over Ed25519 (`ed25519`) and secp256k1 BIP-340 Schnorr (`secp256k1-schnorr`).
Every request is bound to its HTTP method, canonical host, path and query, raw
body SHA-256 digest, timestamp, and single-use nonce.

Because `keyauth` is an extension registered through the `AuthProvider` seam,
projects using the default `session` provider are completely unaffected.

## 1. Enable keyauth in `superschematic.toml`

Set `auth_provider = "keyauth"` and configure `[extension.keyauth]`. Unknown
keys are rejected during config loading.

```toml
auth_provider = "keyauth"

[extension.keyauth]
algorithms = ["ed25519", "secp256k1-schnorr"]
max_clock_skew_seconds = 60
nonce_replay_store = "cache"
replay_fail_closed = true
require_owner_attestation_for_agents = true

[extension.keyauth.federated_issuer]
enabled = true
jwks_url = "https://idp.example.com/.well-known/jwks.json"
issuer = "https://idp.example.com"
audience = "vault-api"
max_voucher_ttl_seconds = 300
```

| Field | Default | Meaning |
| --- | --- | --- |
| `algorithms` | `["ed25519", "secp256k1-schnorr"]` | Allowed `KeySig` signature algorithms. |
| `max_clock_skew_seconds` | `60` | Maximum allowed `|now - ts|` drift in seconds. |
| `nonce_replay_store` | `""` | Optional MemoryStore name used for single-use nonce claims (`NX` + TTL `max(2 * skew, 120s)`). |
| `replay_fail_closed` | `false` | When `true`, returns `503 Service Unavailable` if the nonce store is unavailable instead of degrading open. |
| `require_owner_attestation_for_agents` | `false` | Requires `X-Agent-Owner-Attestation` to pin an agent key's owner before accepting requests for `principal_kind = "agent"`. |
| `federated_issuer.enabled` | `false` | Enables stateless `X-Identity-Voucher` compact JWS verification against the issuer JWKS. |
| `federated_issuer.jwks_url` | `""` | HTTPS JWKS endpoint (required when `enabled = true`). |
| `federated_issuer.issuer` | `""` | Expected `iss` claim (required when `enabled = true`). |
| `federated_issuer.audience` | `""` | Expected `aud` claim (required when `enabled = true`). |
| `federated_issuer.max_voucher_ttl_seconds` | `300` | Maximum allowed `exp - iat` lifetime of a voucher. |

## 2. Declare the public-key binding table

Mark one table in your `authDb` schema with `@publicKeyBindings()` from
`@superschematic/keyauth`. The decorator auto-fills the standard key-binding
columns (`id`, `pubkey`, `algorithm`, `principal_id`, `principal_kind`,
`pinned_owner_pubkey`, `revoked_at`, `created_at`) and lets the Go, TypeScript,
and Rust API generators wire binding lookups and owner pinning.

```ts
import { table } from '@superschematic/db';
import { publicKeyBindings } from '@superschematic/keyauth';

@table('public_key_binding')
@publicKeyBindings()
export abstract class PublicKeyBinding {}
```

## 3. Canonical signing input and wire format

Every signed request builds the canonical UTF-8 payload:

```text
v1
<METHOD>
<host>
<path_and_query>
<body_sha256_hex>
<ts>
<nonce>
```

- `METHOD`: uppercase ASCII HTTP method (`GET`, `POST`, ...).
- `host`: lowercase server-resolved `Host` authority (including non-default
  port if present). Conflicting or multi-valued `X-Forwarded-Host` headers are
  rejected with `401`.
- `path_and_query`: raw request target path plus `?query` when non-empty (or
  `/` if empty).
- `body_sha256_hex`: lowercase hex SHA-256 of the exact request body bytes
  (`e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855` for empty
  bodies).
- `ts`: Unix epoch seconds (base-10 integer).
- `nonce`: caller-chosen single-use opaque token (e.g., UUID v4).

For `ed25519`, the signature is computed directly over the UTF-8 canonical
bytes. For `secp256k1-schnorr` (BIP-340), the signature is computed over the
32-byte `SHA-256(canonical)` digest using 32-byte x-only public keys.

The `Authorization` header carries all parameters as quoted strings:

```text
Authorization: KeySig v1, alg="ed25519", pub="<64-hex>", ts="1700000000", nonce="<uuid>", body_sha256="<64-hex>", sig="<128-hex>"
```

Cross-language golden test vectors live at
`runtime/http/testdata/keysig/vectors.json` and are verified by Go, TypeScript
(Bun, Node, and Cloudflare Workers bundle checks), Rust, and Python test
suites.

## 4. Verification pipeline

Server middleware in Go (`runtime/http/go/keysig`), TypeScript
(`@superschematic/http-runtime/keysig`), and Rust
(`superschematic_http_runtime::keysig`) runs the same ordered pipeline:

1. **Parse header**: malformed `Authorization: KeySig` or disallowed `alg` -> `401`.
2. **Clock skew**: `|now - ts| > max_clock_skew_seconds` -> `401`.
3. **Host resolution**: conflicting `X-Forwarded-Host` -> `401`.
4. **Body digest**: reads up to `@bodyLimit` (returning `413` if exceeded),
   computes SHA-256, compares constant-time against `body_sha256` (`401` on
   mismatch), and restores the body stream for downstream handlers.
5. **Cryptographic verification**: verifies `sig` against `pub` and the canonical
   string (`401` on failure).
6. **Optional nonce replay claim**: atomically claims `keysig:nonce:<pub>:<nonce>`
   in the configured `MemoryStore`. Already-claimed nonces return `401`;
   unavailable stores return `503` when `replay_fail_closed = true`.
7. **Binding and/or federated voucher resolution**:
   - **Binding lookup**: looks up `pub` in `@publicKeyBindings()`. Revoked or
     disabled keys return `401`.
   - **Immutable agent owner pinning**: for `principal_kind = "agent"`, a valid
     `X-Agent-Owner-Attestation` (`alg`, `owner_pub`, `scope`, `ts`, `sig` over
     `v1\nowner-attestation\n<agent_pub>\n<scope_host>\n<ts>`) pins
     `pinned_owner_pubkey` on first use. Any later attestation signed by a
     different owner key is rejected with `403 owner_mismatch`. Verified agents
     populate `Principal{Kind: agent, ActingFor: owner}` and intersect their
     roles with the owner's roles (D158).
   - **Federated voucher (`X-Identity-Voucher`)**: verifies a compact JWS
     (`EdDSA`/`Ed25519`, `ES256`, `RS256`) against a cached JWKS with
     singleflight refresh on unknown `kid`, refresh rate limiting, and bounded
     stale-while-revalidate. Checks `iss`, `aud`, `exp`, `iat`,
     `exp - iat <= max_voucher_ttl_seconds`, and proof-of-possession binding
     (`pubkey` or `cnf.jwk` matching the request `pub`).
   - **Approvals compatibility (D200)**: vouchers with `actor_kind = "workload"`
     map to principal kind `extension` (not `user`), so `Approvals` gates with
     `callers: ["person"]` reject workload callers while accepting
     `actor_kind = "person"` callers.

## 5. Server wiring

### Go

Generated `middleware.go` exports `KeyAuthConfig()` and
`NewPublicKeyBindingStore(db)`. Pass a `*keysig.Verifier` to `Config`:

```go
cfg := vaultapi.KeyAuthConfig()
cfg.Bindings = vaultapi.NewPublicKeyBindingStore(db)
verifier, err := keysig.NewVerifier(cfg)
if err != nil {
    return err
}

err = vaultapi.RegisterRoutes(r, vaultapi.Config{
    DB:              db,
    Logger:          logger,
    KeyAuthVerifier: verifier,
    Implementations: impls,
})
```

### TypeScript (Node, Bun, Cloudflare Workers)

Generated `auth-provider.ts` exports `KEYAUTH_CONFIG` and
`createKeyAuthAuthenticator(...)`, which plugs directly into `buildRouter`:

```ts
import { createKeyAuthAuthenticator } from './generated/api/vault-api';

const authenticator = createKeyAuthAuthenticator({
  bindings,
  nonceStore,
});
```

### Rust (Axum)

Generated `src/auth_provider.rs` exports `keyauth_config()` and
`keyauth_layer(...)` (wrapping `superschematic_http_runtime::keysig::KeySigLayer`):

```rust
let verifier = KeySigVerifier::new(auth_provider::keyauth_config(), bindings)?;
let layer = auth_provider::keyauth_layer(verifier);
```

## 6. SDK signing hooks (Go, TypeScript, Python, Rust)

All four generated SDKs accept a provider-neutral request signer callback beside
their bearer token callbacks, and each runtime provides a `withKeypairSigner`
helper that signs the exact serialized body bytes and optionally attaches
`X-Identity-Voucher` and `X-Agent-Owner-Attestation` headers.

- **Go**: `sdk.AuthConfig{SignRequest: keysig.WithKeypairSigner(privKey, keysig.SignerOptions{VoucherProvider: ...})}`
- **TypeScript**: `auth: withKeypairSigner(privateKey, { algorithm: 'ed25519', voucher: ... })`
- **Python**: `ClientConfig(request_signer=with_keypair_signer(private_key, algorithm="ed25519", voucher=...))`
- **Rust**: `ClientConfig { request_signer: Some(keypair_signer.into_request_signer()), .. }`
