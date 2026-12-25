/*
Information-flow control (IFC) and egress confidentiality lattices for @agents runs (#924).

Zero node: imports so this module runs identically on Bun, Node.js, browsers, and
Cloudflare Workers (workerd). Verified byte-for-byte against runtime/http/testdata/ifc_parity.json
alongside the Rust core (superschematic-ifc), WASM (@superschematic/rules), and Go bindings.
*/

import { isMembersPrincipal } from './share.js';

/** Current persisted FlowState snapshot version. */
export const IFC_SNAPSHOT_VERSION = 1 as const;

/** Default universe identifier for single-tenant deployments. */
export const DEFAULT_IFC_UNIVERSE = 'default';

/** Enforcement mode on an agent definition. */
export type IfcMode = 'enforce' | 'ask-declassify' | 'audit-only';

/** All valid IFC enforcement modes. */
export const IFC_MODES: readonly IfcMode[] = ['enforce', 'ask-declassify', 'audit-only'];

/** Reader set in the confidentiality lattice: Everyone (bottom) or Only(sorted unique principals). */
export type ReaderSet =
  | { readonly kind: 'everyone' }
  | { readonly kind: 'only'; readonly principals: readonly string[] };

/** Ordered classification policy declared via @classificationPolicy. */
export interface ClassificationPolicy {
  readonly name: string;
  readonly levels: readonly string[];
}

/** Table-level classification binding declared via @classification. */
export interface TableClassification {
  readonly policy: string;
  readonly field?: string;
  readonly level?: string;
  readonly monotonic?: boolean;
  readonly overridePermission?: string;
}

/** Confidentiality label over a universe, reader set, and canonical clearance map (level index > 0). */
export interface ConfidentialityLabel {
  readonly universe: string;
  readonly readers: ReaderSet;
  readonly clearances: Readonly<Record<string, number>>;
}

/** Label input accepted by evaluateIfcCommand (matching Rust LabelSnapshot). */
export interface LabelInput {
  readonly universe: string;
  readonly readers: ReaderSet;
  readonly clearances?: Readonly<Record<string, number>>;
  readonly clearanceLevels?: Readonly<Record<string, string>>;
}

/** Provenance reference for an observed read, reveal, attachment, or search hit. */
export interface SourceRef {
  readonly table: string;
  readonly key: string;
  readonly field?: string;
  readonly kind?: string;
}

/** Candidate principal considered when computing eligible declassification approvers. */
export interface ApproverCandidate {
  readonly principal: string;
  readonly clearances?: Readonly<Record<string, number>>;
}

/** Canonical JSON snapshot persisted on AgentRun.ifcFlowState. */
export interface FlowStateSnapshot {
  readonly version: 1;
  readonly universe?: string;
  readonly readers: ReaderSet;
  readonly clearances: Readonly<Record<string, number>>;
  readonly sources: readonly SourceRef[];
}

/** Structured egress violation error matching superschematic-ifc wire JSON. */
export type EgressError =
  | {
      readonly code: 'cross_universe';
      readonly observed: string;
      readonly destination: string;
    }
  | {
      readonly code: 'egress_widens_readers';
      readonly addedReaders: readonly string[];
      readonly destinationIsEveryone: boolean;
      readonly emptyReaderSet: boolean;
    }
  | {
      readonly code: 'classification_downgrade';
      readonly policy: string;
      readonly requiredIndex: number;
      readonly destinationIndex: number;
      readonly requiredLevel?: string;
      readonly destinationLevel?: string;
    };

/** Metadata stored on AgentApproval.ifcDeclassification for ask-declassify holds. */
export interface DeclassificationMetadata {
  readonly observedSources: readonly SourceRef[];
  readonly requiredReaders: ReaderSet;
  readonly requiredClearances: Readonly<Record<string, number>>;
  readonly eligibleApprovers: readonly string[];
  readonly error: EgressError;
}

/** Fail-closed error thrown when policy, team expansion, or label resolution fails. */
export class IfcResolutionError extends Error {
  readonly code: string;
  constructor(code: string, message: string) {
    super(message);
    this.name = 'IfcResolutionError';
    this.code = code;
  }
}

/** Reader set constructors. */
export const ReaderSets = {
  everyone(): ReaderSet {
    return { kind: 'everyone' };
  },
  only(principals: Iterable<string>): ReaderSet {
    return { kind: 'only', principals: sortedUnique(principals) };
  },
  single(principal: string): ReaderSet {
    return { kind: 'only', principals: [principal] };
  },
  empty(): ReaderSet {
    return { kind: 'only', principals: [] };
  },
} as const;

function sortedUnique(items: Iterable<string>): string[] {
  return [...new Set(items)].sort((a, b) => (a < b ? -1 : a > b ? 1 : 0));
}

function normalizeReaderSet(rs: ReaderSet): ReaderSet {
  if (rs.kind === 'everyone') return { kind: 'everyone' };
  return { kind: 'only', principals: sortedUnique(rs.principals) };
}

function normalizeClearances(map: Readonly<Record<string, number>> | undefined): Record<string, number> {
  const out: Record<string, number> = {};
  if (!map) return out;
  for (const key of Object.keys(map).sort()) {
    const idx = map[key];
    if (typeof idx === 'number' && Number.isInteger(idx) && idx > 0) {
      out[key] = idx;
    }
  }
  return out;
}

function joinClearances(
  lhs: Readonly<Record<string, number>>,
  rhs: Readonly<Record<string, number>>,
): Record<string, number> {
  const keys = new Set([...Object.keys(lhs), ...Object.keys(rhs)]);
  const out: Record<string, number> = {};
  for (const key of [...keys].sort()) {
    const a = lhs[key] ?? 0;
    const b = rhs[key] ?? 0;
    const max = a > b ? a : b;
    if (max > 0) out[key] = max;
  }
  return out;
}

function sourceRefEqual(a: SourceRef, b: SourceRef): boolean {
  return a.table === b.table && a.key === b.key && a.field === b.field && a.kind === b.kind;
}

function canonicalSourceRef(src: SourceRef): SourceRef {
  return {
    table: src.table,
    key: src.key,
    ...(src.field !== undefined ? { field: src.field } : {}),
    ...(src.kind !== undefined ? { kind: src.kind } : {}),
  };
}

/** Lattice join for reader sets: Everyone is identity; Only(L) join Only(R) = Only(L intersection R). */
export function joinReaderSets(lhs: ReaderSet, rhs: ReaderSet): ReaderSet {
  const a = normalizeReaderSet(lhs);
  const b = normalizeReaderSet(rhs);
  if (a.kind === 'everyone') return b;
  if (b.kind === 'everyone') return a;
  const rightSet = new Set(b.principals);
  return { kind: 'only', principals: a.principals.filter(p => rightSet.has(p)) };
}

/** Lattice meet for reader sets: Everyone absorbs; Only(L) meet Only(R) = Only(L union R). */
export function meetReaderSets(lhs: ReaderSet, rhs: ReaderSet): ReaderSet {
  const a = normalizeReaderSet(lhs);
  const b = normalizeReaderSet(rhs);
  if (a.kind === 'everyone' || b.kind === 'everyone') return { kind: 'everyone' };
  return { kind: 'only', principals: sortedUnique([...a.principals, ...b.principals]) };
}

/** True iff src can flow to dest without adding unauthorized readers. */
export function canReaderSetFlowTo(src: ReaderSet, dest: ReaderSet): boolean {
  if (src.kind === 'everyone') return true;
  if (dest.kind === 'everyone') return false;
  const allowed = new Set(src.principals);
  return dest.principals.every(p => allowed.has(p));
}

/** True iff principal is admitted by rs. */
export function readerSetContains(rs: ReaderSet, principal: string): boolean {
  if (rs.kind === 'everyone') return true;
  return rs.principals.includes(principal);
}

/** True iff rs is Only([]). */
export function isReaderSetEmpty(rs: ReaderSet): boolean {
  return rs.kind === 'only' && rs.principals.length === 0;
}

/** Registry of ordered @classificationPolicy definitions. */
export class PolicyRegistry {
  readonly #policies = new Map<string, ClassificationPolicy>();

  constructor(policies: readonly ClassificationPolicy[] = []) {
    for (const p of policies) {
      this.register(p);
    }
  }

  register(policy: ClassificationPolicy): void {
    if (!policy.name || !policy.name.trim()) {
      throw new IfcResolutionError('invalid_policy', 'classification policy name must not be empty');
    }
    if (!Array.isArray(policy.levels) || policy.levels.length === 0) {
      throw new IfcResolutionError('invalid_policy', `classification policy "${policy.name}" must declare at least one level`);
    }
    const seen = new Set<string>();
    for (const lvl of policy.levels) {
      if (!lvl || !lvl.trim()) {
        throw new IfcResolutionError('invalid_policy', `classification policy "${policy.name}" contains an empty level`);
      }
      if (seen.has(lvl)) {
        throw new IfcResolutionError('invalid_policy', `classification policy "${policy.name}" lists level "${lvl}" more than once`);
      }
      seen.add(lvl);
    }
    if (this.#policies.has(policy.name)) {
      throw new IfcResolutionError('duplicate_policy', `duplicate classification policy "${policy.name}"`);
    }
    this.#policies.set(policy.name, { name: policy.name, levels: [...policy.levels] });
  }

  get(name: string): ClassificationPolicy | undefined {
    return this.#policies.get(name);
  }

  resolveLevel(policy: string, level: string): number {
    const def = this.#policies.get(policy);
    if (!def) {
      throw new IfcResolutionError('unknown_policy', `unknown classification policy "${policy}"`);
    }
    const idx = def.levels.indexOf(level);
    if (idx < 0) {
      throw new IfcResolutionError('unknown_level', `unknown level "${level}" in classification policy "${policy}"`);
    }
    return idx;
  }

  levelName(policy: string, index: number): string | undefined {
    return this.#policies.get(policy)?.levels[index];
  }

  /** Resolves a clearance map of policy -> levelName or numeric index to canonical index map. */
  resolveClearanceMap(raw: Readonly<Record<string, string | number>> | null | undefined): Record<string, number> {
    const out: Record<string, number> = {};
    if (!raw) return out;
    for (const policy of Object.keys(raw).sort()) {
      const value = raw[policy];
      if (typeof value === 'number') {
        if (!Number.isInteger(value) || value < 0) {
          throw new IfcResolutionError('invalid_clearance', `invalid clearance index ${value} for policy "${policy}"`);
        }
        if (value > 0) out[policy] = value;
      } else if (typeof value === 'string') {
        const idx = this.resolveLevel(policy, value);
        if (idx > 0) out[policy] = idx;
      }
    }
    return out;
  }
}

/** Resolves a LabelInput into a canonical ConfidentialityLabel. */
export function resolveLabelInput(input: LabelInput, policies?: PolicyRegistry): ConfidentialityLabel {
  const clearances = normalizeClearances(input.clearances);
  if (input.clearanceLevels) {
    for (const policy of Object.keys(input.clearanceLevels).sort()) {
      const levelName = input.clearanceLevels[policy]!;
      if (!policies) {
        throw new IfcResolutionError('unknown_policy', `unknown classification policy "${policy}"`);
      }
      const idx = policies.resolveLevel(policy, levelName);
      if (idx > (clearances[policy] ?? 0)) {
        clearances[policy] = idx;
      }
    }
  }
  return {
    universe: input.universe,
    readers: normalizeReaderSet(input.readers),
    clearances: normalizeClearances(clearances),
  };
}

/** Public label within universe. */
export function publicLabel(universe: string = DEFAULT_IFC_UNIVERSE): ConfidentialityLabel {
  return { universe, readers: ReaderSets.everyone(), clearances: {} };
}

/** Restricted label for explicit principals within universe. */
export function restrictedLabel(
  universe: string,
  principals: Iterable<string>,
  clearances?: Readonly<Record<string, number>>,
): ConfidentialityLabel {
  return {
    universe,
    readers: ReaderSets.only(principals),
    clearances: normalizeClearances(clearances),
  };
}

/** Lattice join of two confidentiality labels. */
export function joinLabels(
  lhs: ConfidentialityLabel,
  rhs: ConfidentialityLabel,
): { readonly ok: true; readonly label: ConfidentialityLabel } | { readonly ok: false; readonly error: EgressError } {
  if (lhs.universe !== rhs.universe) {
    return {
      ok: false,
      error: { code: 'cross_universe', observed: lhs.universe, destination: rhs.universe },
    };
  }
  return {
    ok: true,
    label: {
      universe: lhs.universe,
      readers: joinReaderSets(lhs.readers, rhs.readers),
      clearances: joinClearances(lhs.clearances, rhs.clearances),
    },
  };
}

/** Checks whether data with label `src` may flow to `dest`. */
export function checkLabelFlow(
  src: ConfidentialityLabel,
  dest: ConfidentialityLabel,
  policies?: PolicyRegistry,
): EgressError | null {
  if (src.universe !== dest.universe) {
    return { code: 'cross_universe', observed: src.universe, destination: dest.universe };
  }
  const s = normalizeReaderSet(src.readers);
  const d = normalizeReaderSet(dest.readers);
  if (!canReaderSetFlowTo(s, d)) {
    if (d.kind === 'everyone') {
      return {
        code: 'egress_widens_readers',
        addedReaders: [],
        destinationIsEveryone: true,
        emptyReaderSet: isReaderSetEmpty(s),
      };
    }
    const allowed = new Set(s.kind === 'only' ? s.principals : []);
    const added = d.principals.filter(p => !allowed.has(p));
    return {
      code: 'egress_widens_readers',
      addedReaders: added,
      destinationIsEveryone: false,
      emptyReaderSet: isReaderSetEmpty(s),
    };
  }
  const srcClearances = normalizeClearances(src.clearances);
  const dstClearances = normalizeClearances(dest.clearances);
  for (const policy of Object.keys(srcClearances).sort()) {
    const requiredIndex = srcClearances[policy]!;
    const destinationIndex = dstClearances[policy] ?? 0;
    if (destinationIndex < requiredIndex) {
      const requiredLevel = policies?.levelName(policy, requiredIndex);
      const destinationLevel = policies?.levelName(policy, destinationIndex);
      return {
        code: 'classification_downgrade',
        policy,
        requiredIndex,
        destinationIndex,
        ...(requiredLevel !== undefined ? { requiredLevel } : {}),
        ...(destinationLevel !== undefined ? { destinationLevel } : {}),
      };
    }
  }
  return null;
}

/** Human-readable explanation of an EgressError. */
export function formatEgressError(err: EgressError): string {
  switch (err.code) {
    case 'cross_universe':
      return `cross-universe egress denied: observed universe "${err.observed}" cannot flow to "${err.destination}"`;
    case 'egress_widens_readers':
      if (err.emptyReaderSet) {
        return 'egress denied: observed inputs have an empty reader-set intersection; explicit declassification is required';
      }
      if (err.destinationIsEveryone) {
        return 'egress denied: destination is readable by everyone, widening restricted readers';
      }
      return `egress denied: destination widens readers with ${err.addedReaders.join(', ')}`;
    case 'classification_downgrade': {
      const req = err.requiredLevel ? `${err.requiredLevel} (${err.requiredIndex})` : String(err.requiredIndex);
      const dst = err.destinationLevel ? `${err.destinationLevel} (${err.destinationIndex})` : String(err.destinationIndex);
      return `egress denied: classification downgrade on policy "${err.policy}" (required ${req}, destination ${dst})`;
    }
  }
}

/** Monotonic per-run confidentiality tracker persisted on AgentRun.ifcFlowState. */
export class FlowState {
  universe: string | undefined;
  readers: ReaderSet;
  clearances: Record<string, number>;
  sources: SourceRef[];

  constructor(universe?: string) {
    this.universe = universe;
    this.readers = ReaderSets.everyone();
    this.clearances = {};
    this.sources = [];
  }

  isTainted(): boolean {
    return this.readers.kind !== 'everyone' || Object.keys(this.clearances).length > 0;
  }

  observe(label: ConfidentialityLabel, source?: SourceRef): EgressError | null {
    if (this.universe !== undefined && this.universe !== label.universe) {
      return { code: 'cross_universe', observed: this.universe, destination: label.universe };
    }
    if (this.universe === undefined) {
      this.universe = label.universe;
    }
    this.readers = joinReaderSets(this.readers, label.readers);
    this.clearances = joinClearances(this.clearances, label.clearances);
    if (source) {
      const canonical = canonicalSourceRef(source);
      if (!this.sources.some(s => sourceRefEqual(s, canonical))) {
        this.sources.push(canonical);
      }
    }
    return null;
  }

  checkEgress(destination: ConfidentialityLabel, policies?: PolicyRegistry): EgressError | null {
    if (this.universe !== undefined && this.universe !== destination.universe) {
      return { code: 'cross_universe', observed: this.universe, destination: destination.universe };
    }
    const observed: ConfidentialityLabel = {
      universe: destination.universe,
      readers: this.readers,
      clearances: this.clearances,
    };
    return checkLabelFlow(observed, destination, policies);
  }

  eligibleApprovers(candidates: readonly ApproverCandidate[]): string[] {
    const eligible = new Set<string>();
    for (const candidate of candidates) {
      if (!readerSetContains(this.readers, candidate.principal)) continue;
      const clearances = candidate.clearances ?? {};
      let ok = true;
      for (const policy of Object.keys(this.clearances)) {
        if ((clearances[policy] ?? 0) < this.clearances[policy]!) {
          ok = false;
          break;
        }
      }
      if (ok) eligible.add(candidate.principal);
    }
    return sortedUnique(eligible);
  }

  toSnapshot(): FlowStateSnapshot {
    return {
      version: IFC_SNAPSHOT_VERSION,
      ...(this.universe !== undefined ? { universe: this.universe } : {}),
      readers: normalizeReaderSet(this.readers),
      clearances: normalizeClearances(this.clearances),
      sources: this.sources.map(canonicalSourceRef),
    };
  }

  static fromSnapshot(raw: unknown): FlowState {
    if (raw === null || raw === undefined) return new FlowState();
    const snap = (typeof raw === 'string' ? JSON.parse(raw) : raw) as Partial<FlowStateSnapshot>;
    if (!snap || typeof snap !== 'object') {
      throw new IfcResolutionError('invalid_snapshot', 'IFC flow state snapshot must be an object');
    }
    if (snap.version !== IFC_SNAPSHOT_VERSION) {
      throw new IfcResolutionError(
        'invalid_snapshot',
        `unsupported IFC flow state snapshot version ${String(snap.version)}, expected ${IFC_SNAPSHOT_VERSION}`,
      );
    }
    const flow = new FlowState(snap.universe);
    if (!snap.readers || (snap.readers.kind !== 'everyone' && snap.readers.kind !== 'only')) {
      throw new IfcResolutionError('invalid_snapshot', 'IFC flow state snapshot has invalid readers');
    }
    flow.readers = normalizeReaderSet(snap.readers);
    flow.clearances = normalizeClearances(snap.clearances);
    flow.sources = [];
    for (const s of snap.sources ?? []) {
      const canonical = canonicalSourceRef(s);
      if (!flow.sources.some(existing => sourceRefEqual(existing, canonical))) {
        flow.sources.push(canonical);
      }
    }
    return flow;
  }
}

/** Command evaluator matching superschematic-ifc's JSON ABI (for parity tests). */
export function evaluateIfcCommand(command: Record<string, unknown>): Record<string, unknown> {
  const op = command.op;
  const policiesList = Array.isArray(command.policies) ? (command.policies as ClassificationPolicy[]) : [];
  const registry = policiesList.length > 0 ? new PolicyRegistry(policiesList) : undefined;

  switch (op) {
    case 'observe': {
      const flow = FlowState.fromSnapshot(command.state ?? null);
      const label = resolveLabelInput(command.label as LabelInput, registry);
      const err = flow.observe(label, (command.source as SourceRef | null | undefined) ?? undefined);
      if (err) return { ok: false, error: err };
      return { ok: true, state: flow.toSnapshot() };
    }
    case 'check_egress': {
      const flow = FlowState.fromSnapshot(command.state ?? null);
      const dest = resolveLabelInput(command.destination as LabelInput, registry);
      const err = flow.checkEgress(dest, registry);
      if (err) return { ok: false, error: err };
      return { ok: true };
    }
    case 'eligible_approvers': {
      const flow = FlowState.fromSnapshot(command.state ?? null);
      const candidates = Array.isArray(command.candidates) ? (command.candidates as ApproverCandidate[]) : [];
      return { ok: true, approvers: flow.eligibleApprovers(candidates) };
    }
    case 'join': {
      const left = resolveLabelInput(command.left as LabelInput, registry);
      const right = resolveLabelInput(command.right as LabelInput, registry);
      const joined = joinLabels(left, right);
      if (!joined.ok) return { ok: false, error: joined.error };
      return {
        ok: true,
        label: {
          universe: joined.label.universe,
          readers: joined.label.readers,
          clearances: joined.label.clearances,
        },
      };
    }
    default:
      throw new IfcResolutionError('invalid_input', `unknown IFC command op "${String(op)}"`);
  }
}

/**
 * Expands any @team IDs inside `principalIds` into their concrete transitive
 * members by querying the ORM's @teamMembers table fresh on every call (no cache,
 * cycle-safe, fail-closed on query error).
 */
export async function expandAudiencePrincipals(
  orm: object | undefined,
  principalIds: readonly string[],
  customExpander?: (ids: readonly string[]) => Promise<readonly string[]>,
): Promise<string[]> {
  if (principalIds.length === 0) return [];
  if (customExpander) {
    try {
      return sortedUnique(await customExpander(principalIds));
    } catch (err) {
      throw new IfcResolutionError(
        'team_expansion_failed',
        `fail-closed: team membership expansion failed: ${err instanceof Error ? err.message : String(err)}`,
      );
    }
  }
  if (!orm) return sortedUnique(principalIds);

  // Locate a @teamMembers repository on the ORM (def.access === 'teamMembers').
  const teamRepo = Object.values(orm).find(
    (v): v is {
      readonly def?: { readonly access?: string };
      findMany(where: Record<string, unknown>, opts?: { limit?: number; count?: boolean }): Promise<{ rows: Record<string, unknown>[] }>;
    } =>
      typeof v === 'object' &&
      v !== null &&
      (v as { def?: { access?: string } }).def?.access === 'teamMembers' &&
      typeof (v as { findMany?: unknown }).findMany === 'function',
  );
  if (!teamRepo) return sortedUnique(principalIds);

  try {
    const sysOrm = typeof (orm as { asSystem?: unknown }).asSystem === 'function' ? (orm as { asSystem(): object }).asSystem() : orm;
    const sysTeamRepo =
      Object.values(sysOrm).find(
        (v): v is typeof teamRepo =>
          typeof v === 'object' &&
          v !== null &&
          (v as { def?: { access?: string } }).def?.access === 'teamMembers' &&
          typeof (v as { findMany?: unknown }).findMany === 'function',
      ) ?? teamRepo;

    const concrete = new Set<string>();
    const visitedTeams = new Set<string>();
    let frontier = [...new Set(principalIds.map(String))];

    while (frontier.length > 0) {
      const batch = frontier.filter(id => !visitedTeams.has(id));
      frontier = [];
      if (batch.length === 0) break;
      for (const id of batch) visitedTeams.add(id);

      const res = await sysTeamRepo.findMany({ team: { in: batch } }, { limit: 10000, count: false });
      const rows = res?.rows ?? [];
      const teamsWithMembers = new Set<string>();
      for (const row of rows) {
        const teamId = row.team !== undefined && row.team !== null ? String(row.team) : '';
        const memberId = row.member !== undefined && row.member !== null ? String(row.member) : '';
        if (!teamId || !memberId) continue;
        teamsWithMembers.add(teamId);
        if (!visitedTeams.has(memberId)) {
          frontier.push(memberId);
        }
      }
      // Principals that are not teams with members remain as concrete principals.
      for (const id of batch) {
        if (!teamsWithMembers.has(id)) {
          concrete.add(id);
        }
      }
    }
    return sortedUnique(concrete);
  } catch (err) {
    throw new IfcResolutionError(
      'team_expansion_failed',
      `fail-closed: @teamMembers expansion failed: ${err instanceof Error ? err.message : String(err)}`,
    );
  }
}

/** Parses an @audience row's effectiveAudience or audienceNamed column (Postgres array or SQLite JSON text). */
function parsePrincipalList(raw: unknown): string[] | null {
  if (raw === null || raw === undefined) return null;
  if (Array.isArray(raw)) return raw.map(String);
  if (typeof raw === 'string') {
    const trimmed = raw.trim();
    if (!trimmed) return null;
    try {
      const parsed = JSON.parse(trimmed);
      if (Array.isArray(parsed)) return parsed.map(String);
    } catch {
      throw new IfcResolutionError('invalid_audience', `fail-closed: malformed effectiveAudience JSON: ${trimmed}`);
    }
  }
  throw new IfcResolutionError('invalid_audience', `fail-closed: unsupported audience list value of type ${typeof raw}`);
}

export interface ResolveRowLabelOptions {
  readonly universe?: string;
  readonly classification?: TableClassification;
  readonly policies?: PolicyRegistry;
  readonly ownerField?: string;
  readonly orm?: object;
  readonly expandTeams?: (ids: readonly string[]) => Promise<readonly string[]>;
  /** For @decrypted reveals, restricts readers to principals holding the reveal permission. */
  readonly revealAuthorizedPrincipals?: readonly string[];
}

/**
 * Resolves the effective ConfidentialityLabel of a database row (or @decrypted reveal),
 * expanding any @team IDs freshly and failing closed on any missing or invalid metadata.
 */
export async function resolveRowLabel(
  row: Readonly<Record<string, unknown>>,
  options: ResolveRowLabelOptions = {},
): Promise<ConfidentialityLabel> {
  const universe = options.universe ?? DEFAULT_IFC_UNIVERSE;

  let readers: ReaderSet = ReaderSets.everyone();
  if ('effectiveAudience' in row && row.effectiveAudience !== undefined) {
    const list = parsePrincipalList(row.effectiveAudience);
    // A list that names the members is everyone's, as a null is (#1360).
    if (list !== null && !list.some(isMembersPrincipal)) {
      const expanded = await expandAudiencePrincipals(options.orm, list, options.expandTeams);
      readers = ReaderSets.only(expanded);
    }
  } else if (typeof row.audience === 'string') {
    const aud = row.audience;
    if (aud === 'everyone' || aud === 'public') {
      readers = ReaderSets.everyone();
    } else if (aud === 'private') {
      const ownerKey = options.ownerField ?? ('ownerId' in row ? 'ownerId' : 'createdBy');
      const owner = row[ownerKey];
      if (owner === null || owner === undefined || String(owner).trim() === '') {
        throw new IfcResolutionError('missing_owner', `fail-closed: private row is missing owner field "${ownerKey}"`);
      }
      const expanded = await expandAudiencePrincipals(options.orm, [String(owner)], options.expandTeams);
      readers = ReaderSets.only(expanded);
    } else if (aud === 'named') {
      const named = parsePrincipalList(row.audienceNamed) ?? [];
      const ownerKey = options.ownerField ?? ('ownerId' in row ? 'ownerId' : 'createdBy');
      const owner = row[ownerKey];
      const combined = owner !== null && owner !== undefined && String(owner).trim() !== '' ? [String(owner), ...named] : named;
      const expanded = await expandAudiencePrincipals(options.orm, combined, options.expandTeams);
      readers = ReaderSets.only(expanded);
    } else {
      throw new IfcResolutionError('unresolved_audience', `fail-closed: row audience "${aud}" requires resolved effectiveAudience`);
    }
  }

  if (options.revealAuthorizedPrincipals !== undefined) {
    const revealExpanded = await expandAudiencePrincipals(options.orm, options.revealAuthorizedPrincipals, options.expandTeams);
    readers = joinReaderSets(readers, ReaderSets.only(revealExpanded));
  }

  const clearances: Record<string, number> = {};
  if (options.classification) {
    const cls = options.classification;
    if (!options.policies) {
      throw new IfcResolutionError('unknown_policy', `fail-closed: missing PolicyRegistry for @classification policy "${cls.policy}"`);
    }
    const rawLevel = cls.level ?? (cls.field ? row[cls.field] : undefined);
    if (typeof rawLevel !== 'string' || rawLevel.trim() === '') {
      throw new IfcResolutionError(
        'missing_classification',
        `fail-closed: classified row is missing level for policy "${cls.policy}"${cls.field ? ` (field "${cls.field}")` : ''}`,
      );
    }
    const idx = options.policies.resolveLevel(cls.policy, rawLevel);
    if (idx > 0) clearances[cls.policy] = idx;
  }

  return { universe, readers, clearances };
}

/**
 * Enforces @classification({ monotonic: true, overridePermission? }) on row updates.
 * Throws IfcResolutionError if the update attempts to lower the classification level
 * without holding overridePermission.
 */
export function enforceClassificationMonotonicity(
  classification: TableClassification,
  policies: PolicyRegistry,
  previousLevel: string,
  nextLevel: string,
  callerPermissions: readonly string[],
  coversFn: (held: string, needed: string) => boolean = (a, b) => a === b || a === '*',
): void {
  if (!classification.monotonic) return;
  const prevIdx = policies.resolveLevel(classification.policy, previousLevel);
  const nextIdx = policies.resolveLevel(classification.policy, nextLevel);
  if (nextIdx >= prevIdx) return;
  const override = classification.overridePermission;
  if (override && callerPermissions.some(p => coversFn(p, override))) return;
  throw new IfcResolutionError(
    'classification_monotonic_violation',
    `classification on policy "${classification.policy}" is monotonic and cannot be lowered from "${previousLevel}" to "${nextLevel}"${override ? ` without permission "${override}"` : ''}`,
  );
}

export interface HardenNewRowOptions {
  readonly universe?: string;
  readonly hasAudience?: boolean;
  readonly ownerField?: string;
  readonly classification?: TableClassification;
  readonly policies?: PolicyRegistry;
  /** When true (default), auto-narrows unspecified audience/classification to match FlowState. */
  readonly autoRestrict?: boolean;
  readonly orm?: object;
  readonly expandTeams?: (ids: readonly string[]) => Promise<readonly string[]>;
}

/**
 * Built-in hardening rule: when a tainted run creates a new @audience or @classification
 * row, defaults unspecified audience/classification to be at least as restrictive as
 * FlowState, then validates that the resulting row label satisfies FlowState.checkEgress.
 */
export async function hardenNewRowForFlow(
  flow: FlowState,
  values: Readonly<Record<string, unknown>>,
  options: HardenNewRowOptions = {},
): Promise<{ readonly values: Record<string, unknown>; readonly error: EgressError | null }> {
  const out: Record<string, unknown> = { ...values };
  const autoRestrict = options.autoRestrict ?? true;

  if (flow.isTainted() && autoRestrict) {
    if (options.hasAudience && (out.audience === undefined || out.audience === null) && flow.readers.kind === 'only') {
      const principals = flow.readers.principals;
      const ownerKey = options.ownerField ?? ('ownerId' in out ? 'ownerId' : 'createdBy');
      const owner = out[ownerKey] !== undefined && out[ownerKey] !== null ? String(out[ownerKey]) : undefined;
      if (principals.length === 1 && owner && principals[0] === owner) {
        out.audience = 'private';
        out.effectiveAudience = [owner];
      } else if (principals.length > 0) {
        out.audience = 'named';
        out.audienceNamed = [...principals];
        out.effectiveAudience = [...principals];
      }
    }
    if (options.classification?.field && options.policies) {
      const policy = options.classification.policy;
      const requiredIdx = flow.clearances[policy] ?? 0;
      if (requiredIdx > 0 && (out[options.classification.field] === undefined || out[options.classification.field] === null)) {
        const lvl = options.policies.levelName(policy, requiredIdx);
        if (lvl !== undefined) {
          out[options.classification.field] = lvl;
        }
      }
    }
  }

  const destLabel = await resolveRowLabel(out, {
    universe: options.universe ?? flow.universe ?? DEFAULT_IFC_UNIVERSE,
    ...(options.classification ? { classification: options.classification } : {}),
    ...(options.policies ? { policies: options.policies } : {}),
    ...(options.ownerField ? { ownerField: options.ownerField } : {}),
    ...(options.orm ? { orm: options.orm } : {}),
    ...(options.expandTeams ? { expandTeams: options.expandTeams } : {}),
  });
  const err = flow.checkEgress(destLabel, options.policies);
  return { values: out, error: err };
}

export interface SandboxIfcBoundaryCheck {
  readonly allowed: boolean;
  readonly auditedOptIn: boolean;
  readonly reason?: string;
}

/**
 * Sandbox boundary hardening: refuses enableInternet: true when an agent definition
 * permits maxClearance > lowest level or confidential reads unless
 * allowUntrustedInternetWithConfidentialReads: true is explicitly set (and audited).
 */
export function checkSandboxIfcBoundary(
  definition: Readonly<Record<string, unknown>>,
  enableInternet: boolean,
  options: {
    readonly policies?: PolicyRegistry;
    readonly permitsConfidentialReads?: boolean;
  } = {},
): SandboxIfcBoundaryCheck {
  if (!enableInternet) {
    return { allowed: true, auditedOptIn: false };
  }

  let hasNonZeroClearance = false;
  const maxClearance = (definition.ifcMaxClearance ?? definition.maxClearance) as Record<string, string | number> | null | undefined;
  if (maxClearance && typeof maxClearance === 'object') {
    for (const [policy, rawLevel] of Object.entries(maxClearance)) {
      if (typeof rawLevel === 'number') {
        if (rawLevel > 0) hasNonZeroClearance = true;
      } else if (typeof rawLevel === 'string' && rawLevel.trim() !== '') {
        if (options.policies?.get(policy)) {
          if (options.policies.resolveLevel(policy, rawLevel) > 0) hasNonZeroClearance = true;
        } else if (rawLevel.toLowerCase() !== 'none' && rawLevel.toLowerCase() !== 'public') {
          hasNonZeroClearance = true;
        }
      }
    }
  }

  const confidentialPermitted = Boolean(options.permitsConfidentialReads || hasNonZeroClearance);
  if (!confidentialPermitted) {
    return { allowed: true, auditedOptIn: false };
  }

  const limits = (definition.limits as Record<string, unknown> | null | undefined) ?? {};
  const explicitOptIn = Boolean(
    definition.allowUntrustedInternetWithConfidentialReads === true ||
      limits.allowUntrustedInternetWithConfidentialReads === true,
  );
  if (explicitOptIn) {
    return {
      allowed: true,
      auditedOptIn: true,
      reason: 'enableInternet allowed via explicit allowUntrustedInternetWithConfidentialReads opt-in',
    };
  }
  return {
    allowed: false,
    auditedOptIn: false,
    reason:
      'SandboxSpec refused enableInternet: true because this agent permits confidential reads or maxClearance > none; set allowUntrustedInternetWithConfidentialReads: true to explicitly opt in (audited)',
  };
}
