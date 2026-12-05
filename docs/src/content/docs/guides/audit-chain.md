---
title: Tamper-evident audit logs and decision receipts
description: "Append-only hash-chained audit logs (@auditChain, chained @accessLog), additive governance floors (Approvals floorFrom), signed offline-verifiable decision receipts, and superschematic audit verify."
sidebar:
  order: 4.7
---

Regulated workflows need two cryptographic proofs that plain application logs
cannot provide: proof that no audit row was altered, reordered, deleted, or
transplanted across tenants after the fact, and proof of which exact policy
rules and sign-offs authorized (or refused) a gated transition.

Superschematic declares both in the database schema. The compiler adds the
sequence and SHA-256 chain columns, database-enforced immutability triggers on
PostgreSQL and SQLite, append-only repositories with per-scope serialization
across Go, TypeScript, and Rust, conjunctive `floorFrom` governance gates,
Ed25519-signed decision receipts, and an offline CLI verifier
(`superschematic audit verify`).

## Schema authoring

### Declare an `@auditChain` table

Import `auditChain` (and optionally `accessLog`) from `@superschematic/db`:

```ts
// schemas/services/governance-db/src/audit.schema.ts
import { Generic, Identity } from "superscalar";
import {
  AutoGenerate,
  accessLog,
  auditChain,
  key,
  tenantScoped,
} from "@superschematic/db";

@tenantScoped()
@auditChain<SecurityAudit>({
  scopeField: "tenantId",
  signingKeyEnv: "AUDIT_SIGNING_KEY",
  retentionDays: 2555,
})
export abstract class SecurityAudit {
  @key id!: AutoGenerate<Identity.UUID>;
  action!: string;
  actorId!: string;
  payload!: Generic.JSON;
}

@tenantScoped()
@accessLog({
  chained: true,
  scopeField: "tenantId",
  signingKeyEnv: "AUDIT_SIGNING_KEY",
  retentionDays: 2555,
})
export abstract class AccessEvent {}
```

When a table is `@auditChain` or `@accessLog({ chained: true })`, the loader
automatically appends:

- `seq` (`BIGINT NOT NULL`): strictly monotonic per-scope sequence starting at `1`
- `prevHash` (`CHAR(64) NOT NULL`): SHA-256 hex digest of entry `seq - 1`, or 64 zero characters (`GENESIS_HASH`) for `seq = 1`
- `entryHash` (`CHAR(64) NOT NULL`): canonical TLV SHA-256 digest folding `scopeId`, `seq`, `prevHash`, `createdAt` (UTC microseconds), and canonical JSON payload
- `createdAt` (`TIMESTAMPTZ DEFAULT statement_timestamp() NOT NULL` on Postgres; UTC text on SQLite)
- Unique index over `(scope_field, seq)` (or `(seq)` when unscoped)

On `@tenantScoped()` tables (see [Multi-tenancy](/superschematic/guides/multi-tenancy/)),
`scopeField` defaults to `"tenantId"` when omitted so each tenant owns an
independent hash chain and writers in different tenants never contend.

### Compile-time refusals

The loader fails closed at `superschematic check` / `superschematic build` if:

- An `@auditChain` table declares mutable lifecycle fields (`updatedAt`, `updatedBy`, `deletedAt`, `deletedBy`)
- An API declares `UpdateOne` or `DeleteOne` `@tableOperation` routes against an `@auditChain` or decision receipt table
- `signingKeyEnv` is set on `@auditChain`, `@accessLog`, `Approvals.gates.<state>.receipts`, or `@versionGraph({ receipts })` without a matching `Secret<string>` field in an `@envVars` class
- `Approvals.gates.<state>.floorFrom` points at a missing table or non-relation field, or `receipts.table` does not name a DB table

## Canonical hashing and cross-language parity

Every language implementation (pure Rust crate `superschematic-audit`, Go
`runtime/schema/go/audit`, TypeScript `runtime/http/typescript/src/audit.ts`,
Rust HTTP runtime `runtime/http/rust/src/audit.rs`, and the offline CLI
`internal/auditverify`) is held byte-for-byte to the same committed vector file
(`testdata/audit_vectors.json`):

1. **Hash version**: `0x02` prefix byte.
2. **Length-prefixed TLV fields** (each `[tag: u8][len: u32 BE][bytes]`):
   - `0x01`: `scope_id` UTF-8 (`"global"` when unscoped)
   - `0x02`: `seq` big-endian signed 64-bit integer
   - `0x03`: `prev_hash` 64-character lowercase hex UTF-8
   - `0x04`: `created_at_micros` big-endian signed 64-bit UTC microseconds (truncated to microsecond storage precision to match Postgres `TIMESTAMPTZ`)
   - `0x05`: canonical JSON payload UTF-8 (compact, keys sorted lexicographically by UTF-8 bytes, RFC 8259 string escaping without HTML escaping)
3. **Signatures**: Ed25519 over the UTF-8 bytes of the 64-character lowercase
   hex digest (`checkpointDigest` or `receiptDigest`), encoded as unpadded
   base64url, with RFC 7638 JWK thumbprint `keyId` for key rotation.

## Database immutability and retention pruning

SQL generation (`sqlgen`) and migrations (`sqlmigrate`) install `BEFORE UPDATE
OR DELETE` immutability triggers (`audit_chain_immutable`) on every `@auditChain`,
chained `@accessLog`, and decision receipt table on both PostgreSQL and SQLite:

- Any direct `UPDATE` is unconditionally rejected (`ERRCODE = '55000'` on Postgres; `RAISE(ABORT, ...)` on SQLite).
- Any direct `DELETE` is rejected unless, on PostgreSQL tables with `retentionDays > 0`, the deleting transaction sets the transaction-local signed checkpoint GUC `app.audit_prune_checkpoint` and deletes only rows older than `retentionDays`.

## Concurrency and append-only repositories

Generated Go, TypeScript, and Rust repositories for `@auditChain` tables expose
append-only writes and verification/export methods:

- `append` / `Append` / `append_audit_chain_tx`: runs inside the caller's
  transaction, acquires `pg_advisory_xact_lock(hashtextextended('<table>:<scope>', 0))`
  on PostgreSQL (or `BEGIN IMMEDIATE` on SQLite), reads the latest `(seq, entry_hash)`
  for that scope, computes `seq + 1` and `entry_hash`, and inserts the row.
  Concurrent writers to the same scope serialize cleanly with zero unique-key
  collisions while writers to different scopes never block one another.
- `verifyChain` / `VerifyChain` / `verify_audit_chain`: replays the scope's
  chain and returns the verified head `(headSeq, headHash, entryCount)` or an
  error pinpointing the exact `(scope_id, seq)` of any tampered payload,
  reordered row, deleted gap, or cross-scope row lift.
- `exportChain` / `ExportChain` / `export_audit_chain`: verifies the chain and
  emits a self-contained JSON bundle with a signed head checkpoint.

## Governance floors (`floorFrom`) and signed decision receipts

`Approvals` gates accept two optional properties:

- `floorFrom`: points at a higher-scope policy table (such as org-wide
  compliance rules) with `{ schema, link, in? }`. Every applicable requirement
  from `floorFrom` is evaluated **conjunctively** alongside `requirementsFrom`
  (or static gate requirements). Lower-scope project rules can add stricter
  requirements, never weaken, override, or remove a floor requirement.
- `receipts`: `{ table, recordRefusals?, signingKeyEnv? }` attaches a
  structured `DecisionReceipt` snapshot of all evaluated rules (both floor and
  lower-scope rules plus pinned field values) and evidence (all live sign-offs,
  caller assurances, and missing requirements on refusal):
  - On **accepted** transitions, the receipt is returned on the change set and
    persisted atomically inside the transition's transaction.
  - On **refused** transitions (when `recordRefusals: true`), the receipt is
    attached to the veto details so host adapters persist it in an independent
    audit transaction even when the business transaction rolls back.

`@versionGraph` roots also accept `receipts: { table, recordRefusals?, signingKeyEnv? }`
so release operations can mint and persist signed release receipts pinning the
root ID, commit hash, parent commit hash, release tag, and actor provenance.

```ts
export abstract class DecisionReceipt {}

export abstract class ChangeRequest
  implements
    Approvals<
      ChangeRequest,
      {
        gates: {
          merged: {
            resetOn: [];
            pinOn: ["headSha"];
            floorFrom: { schema: "OrgPolicy"; link: "org"; in: "orgIds" };
            requirementsFrom: { schema: "ProjectRule"; link: "project"; in: "projectIds" };
            receipts: {
              table: "DecisionReceipt";
              recordRefusals: true;
              signingKeyEnv: "AUDIT_SIGNING_KEY";
            };
          };
        };
      }
    >
{
  @key id!: AutoGenerate<Identity.UUID>;
  headSha!: string;
  orgIds!: Identity.UUID[];
  projectIds!: Identity.UUID[];
  status!: Workflow<{
    states: ["open", "merged"];
    transitions: [{ from: "open"; to: "merged" }];
  }>;
  createdBy!: Identity.UUID;
}
```

## Offline verification CLI

Verify exported audit chains and decision receipts completely offline (no
database, no network, no secrets required):

```sh
# Verify a signed chain export bundle
superschematic audit verify export.json --pubkey audit.pub.pem

# Verify a single decision receipt or a JSON array of receipts
superschematic audit verify receipt.json --pubkey audit.pub.pem --json

# Support key rotation by passing multiple --pubkey flags (matched by keyId)
superschematic audit verify export.json --pubkey key-2025.pub.pem --pubkey key-2026.pub.pem
```

Exit code `0` confirms intact hash chaining and valid Ed25519 signatures. Any
tampered entry, missing sequence number, reordered row, cross-scope row lift,
or invalid signature exits non-zero with the exact `(scope_id, seq)` or receipt
ID that failed verification.
