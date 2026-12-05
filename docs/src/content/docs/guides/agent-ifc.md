---
title: Information-flow control for agent runs
description: Track what confidential rows an agent run reads and enforce reader-set and classification egress lattices before any write, notification, or outbound message leaves its audience.
sidebar:
  order: 5.696
---

Access control (`@audience`, `@team`, `@accessGrants`, `@decrypted`) governs what
an agent run may read. Information-flow control (IFC) governs where data the run
has read is allowed to flow: once a run reads a private or classified row, it
cannot leak that data into a wider audience, a lower classification level, or an
outbound message without explicit declassification.

## The confidentiality lattice

Every observed input and every outbound destination carries a
`ConfidentialityLabel` formed by the product of three components:

1. **Universe / tenant scope** (`universe`): every read and egress must stay
   within the same universe. Cross-universe reads or writes are always refused
   with `403 cross_universe`.
2. **Reader set** (`ReaderSet`): `everyone` (bottom element) or `only(principals)`
   derived from `@audience` and freshly expanded `@teamMembers`.
   - Lattice join intersects reader sets: `only(L) join only(R) = only(L intersection R)`.
   - Flow `src -> dst` is allowed iff `dst` adds zero readers beyond `src`
     (`everyone` may flow anywhere; `only(S)` may flow to `only(D)` iff `D` is a
     subset of `S`; `only(S)` never flows to `everyone`).
   - Disjoint reads (`{alice} join {bob} = only({})`) collapse to the empty
     reader set, blocking all shared writes until an `agents.ifcAdmin`
     declassifies the exact payload.
3. **Classification clearances** (`clearances`): ordered levels declared with
   `@classificationPolicy` and bound to tables with `@classification`.
   - Lattice join takes the component-wise maximum level index across policies.
   - Flow requires the destination's level index to be at least the observed
     level index for every policy; otherwise egress fails with
     `classification_downgrade`.

The lattice core lives in the zero-I/O Rust crate `superschematic-ifc`
(`runtime/engine/rust/ifc`), is exposed over WASM (`@superschematic/rules`) and
cgo (`runtime/rules/go`), and has parity-verified runtime implementations in
TypeScript (`@superschematic/http-runtime/ifc`), Go (`runtime/http/go/ifc`), and
Rust (`superschematic_http_runtime::ifc`).

## Declare classification policies and bindings

Declare ordered sensitivity levels in your database schema using
`@classificationPolicy` and attach them to tables with `@classification`:

```ts
import { AutoGenerate, Identity } from "superscalar";
import {
  agents,
  audience,
  classification,
  classificationPolicy,
  key,
} from "@superschematic/db";

@classificationPolicy({
  name: "personnel",
  levels: ["none", "internal", "confidential"],
})
export abstract class PersonnelClassification {}

@audience<CandidateNote>({ owner: "ownerId" })
@classification<CandidateNote>({
  policy: "personnel",
  field: "classification",
  monotonic: true,
  overridePermission: "personnel.declassify",
})
export class CandidateNote {
  @key id: AutoGenerate<Identity.UUID>;
  ownerId: Identity.UUID;
  classification: "none" | "internal" | "confidential";
  body: string;
}
```

The loader verifies that:

- Every `@classificationPolicy` declares a unique non-empty name and a non-empty
  ordered list of unique level names (index `0` is the lowest level).
- Every `@classification` references an existing policy and provides either a
  static `level` or a table `field` whose values match the policy's levels.
- `overridePermission` is only used when `monotonic: true` is set.

On API methods that send data outside the application boundary (webhooks, third-party
APIs, email/SMS relays), mark the operation with `@autonomy("externalEgress")`
(which defaults to `ask` and always runs an IFC egress check before execution).

## Auto-filled `@agents` IFC columns

The loader automatically adds IFC columns to your `@agents` tables unless you
declare them explicitly:

- `@agents("definitions")`:
  - `ifcMode`: `"enforce" | "ask-declassify" | "audit-only"` (default
    `"ask-declassify"`).
  - `ifcMaxClearance`: optional JSON map of `policy -> level` bounding the
    maximum sensitivity the agent is configured to handle.
  - `allowUntrustedInternetWithConfidentialReads`: boolean (default `false`)
    required to opt in to raw sandbox internet access when confidential reads
    are permitted.
- `@agents("runs")`:
  - `ifcFlowState`: JSONB snapshot of the run's monotonic `FlowState`
    (`version`, `universe`, `readers`, `clearances`, `sources`), persisted
    durably across turns and sandbox restarts.
  - `ifcEgressBlocks`: count of egress attempts blocked by IFC.
  - `ifcDeclassifications`: count of parameter-bound declassifications executed.
- `@agents("approvals")`:
  - `ifcDeclassification`: JSONB metadata recording observed sources, required
    reader set, required clearances, destination label, and strictly filtered
    `eligibleApprovers`.

## Enforcement modes

- **`enforce`**: immediately rejects widening or downgrading egress with
  `403` (`egress_widens_readers`, `classification_downgrade`, or
  `cross_universe`), increments `AgentRun.ifcEgressBlocks`, and writes an
  `ifcEgressBlock` entry to `@accessLog`.
- **`ask-declassify`**: holds the exact payload behind a SHA-256 parameter-bound
  `AgentApproval` (`428 approval_required`). Eligible approvers are filtered
  strictly to principals inside the observed `ReaderSet` who also hold every
  required clearance. Unauthorized principals are never notified and receive
  `403` if they attempt to decide the approval. Changing even a single character
  of the payload invalidates the approval hash and supersedes open approvals.
  When the reader set is empty (`only({})`), only a principal holding
  `agents.ifcAdmin` may decide the declassification.
- **`audit-only`**: records an `ifcAudit` event without blocking egress, for
  safe rollout and policy tuning.

## Built-in hardening

- **Monotonic persistence**: `AgentRun.ifcFlowState` is updated and committed
  before observed data is returned to the run. It never loosens across turns or
  sandbox restarts, even if a source row later becomes public.
- **Fresh team expansion**: `@teamMembers` memberships are expanded freshly at
  both observation time and egress time with no stale cache, failing closed if
  expansion fails.
- **New-row defaults**: when a tainted run creates a new `@audience` or
  `@classification` row (`prepareNewRow`), the runtime defaults or requires the
  new row's audience and classification to be at least as restrictive as the
  run's `FlowState`.
- **Sandbox internet boundary**: starting a sandbox with `enableInternet: true`
  is refused whenever the agent definition permits confidential reads or sets
  `ifcMaxClearance` above the lowest level, unless
  `allowUntrustedInternetWithConfidentialReads: true` is explicitly set (which
  is audited via `ifcAudit`).

See [Agent runs](/superschematic/guides/agent-runs/) for the full orchestration
model and [Decorators](/superschematic/reference/decorators/) for all schema
decorators.
