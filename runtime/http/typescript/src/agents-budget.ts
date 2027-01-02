import type { PlainRepository, RelationDefinition } from './orm.js';
import type { CoreCaller } from './rules.js';
import { idKey } from './uuid.js';

type Values = Record<string, any>;
interface Usage {
  used?: number;
  overruns?: readonly { schema: string; id: string }[];
}
interface Budget {
  checkReserve?(key: unknown, input: { meter: string; amount: number }, options: { caller: CoreCaller }): Promise<{ fits: boolean }>;
  recordUsage?(key: unknown, input: { meter: string; amount: number }, options: { caller: CoreCaller }): Promise<Usage>;
}
type Repository = Pick<PlainRepository<Values>, 'createOne' | 'findOne' | 'updateOne'> & { budget?: Budget };

interface BudgetContext {
  orm: any;
  dispatcher: CoreCaller;
  meter: string;
  schema: string;
  totalRelation?: RelationDefinition;
  controlsOf(db: any): Repository;
  repository(db: any, member: string): Repository;
  runs(): Repository;
  parentOf(run: Values | null): string | undefined;
  warn(id: string, payload: Values): Promise<void>;
  pause(agent: string): Promise<void>;
}

/**
 * What a use that took a budget's meter from before to after crossed of a
 * budget of limit (undefined for none) that warns at warnAt percent (D158):
 * a warning as it crosses the threshold, once, and the cap at the limit.
 */
export function budgetCrossing(before: number, after: number, limit: number | undefined, warnAt: number): { readonly warns: boolean; readonly capped: boolean } {
  return {
    warns: limit !== undefined && limit > 0 && before * 100 < warnAt * limit && after * 100 >= warnAt * limit,
    capped: limit !== undefined && after >= limit,
  };
}

export function createAgentBudget({
  orm, dispatcher, meter, schema, totalRelation, controlsOf, repository, runs, parentOf, warn, pause,
}: BudgetContext) {
  const controlOf = async (db: any, agent: string | null): Promise<Values> => {
    const controls = controlsOf(db);
    const found = await controls.findOne(agent === null ? { agent: { isNull: true } } : { agent: { eq: agent } });
    if (found) return found;
    const every = agent === null ? null : await controlOf(db, null);
    return controls.createOne({
      agent,
      ...(totalRelation && every && every[totalRelation.column] !== undefined ? { [totalRelation.column]: every[totalRelation.column] } : {}),
    });
  };

  /** Whether a Budget repository's meter fits one more unit; true for one with no Budget. */
  const fits = async (repository: Repository | undefined, key: unknown): Promise<boolean> => {
    if (!repository?.budget?.checkReserve || key === null || key === undefined) return true;
    const answer = await repository.budget.checkReserve(key, { meter, amount: 1 }, { caller: dispatcher });
    return Boolean(answer?.fits);
  };

  const totalOf = (db: any, control: Values): { repository?: Repository; key?: unknown } => {
    if (!totalRelation) return {};
    return { repository: repository(db, totalRelation.target), key: control[totalRelation.column] };
  };

  /** Where the agent stands: paused (itself or every agent), and whether it or every agent is over its cap. */
  const standing = async (db: any, agent: string): Promise<{ paused: boolean; reason?: string; agentCapped: boolean; totalCapped: boolean }> => {
    const every = await controlOf(db, null);
    const own = await controlOf(db, agent);
    const controls = controlsOf(db);
    const total = totalOf(db, totalRelation && own[totalRelation.column] ? own : every);
    const totalCapped = !(await fits(total.repository, total.key));
    // The agent's own meter answers for every scope it spends within: past every agent's cap it fits nowhere, which is not its own cap.
    const agentCapped = !totalCapped && !(await fits(controls, own.id));
    if (every.paused) return { paused: true, reason: String(every.pausedReason ?? 'stopped'), agentCapped, totalCapped };
    if (own.paused) return { paused: true, reason: String(own.pausedReason ?? 'stopped'), agentCapped, totalCapped };
    return { paused: false, agentCapped, totalCapped };
  };

  // A shared total was already charged by the child. Check the ancestor's
  // own cap against its rolled-up cost without charging the total again.
  const charge = async (agent: string, row: Values, amount: number, rolledUp?: { before: number; after: number }) => {
    const budget = controlsOf(orm).budget;
    const usage = rolledUp === undefined
      ? await budget?.recordUsage?.(row.id, { meter, amount }, { caller: dispatcher })
      : undefined;
    const after = rolledUp?.after ?? Number(usage?.used ?? 0);
    const limit = row.budgetLimit == null ? undefined : Number(row.budgetLimit);
    const warnAt = Number(row.warnAt ?? 80);
    const crossing = budgetCrossing(rolledUp?.before ?? after - amount, after, limit, warnAt);
    if (crossing.warns) await warn(String(row.id), { used: after, limit, warnAt });
    if (crossing.capped || usage?.overruns?.some(o => o.schema === schema && String(o.id) === String(row.id))) {
      await pause(agent);
    }
  };

  const meterUsage = async (agent: string, amount: number, runId?: string): Promise<void> => {
    if (amount <= 0) return;
    const canCharge = Boolean(controlsOf(orm).budget?.recordUsage);
    const own = canCharge ? await controlOf(orm, agent) : null;
    if (own) await charge(agent, own, amount);
    if (!runId) return;

    const childRow = await runs().findOne({ id: { eq: runId } });
    let parent = parentOf(childRow);
    const visitedRuns = new Set<string>([runId]);
    const meteredAgents = new Set<string>([agent]);
    const childTotalKey = totalRelation && own ? own[totalRelation.column] : undefined;
    while (parent && !visitedRuns.has(parent)) {
      visitedRuns.add(parent);
      const ancestor = await runs().findOne({ id: { eq: parent } });
      if (!ancestor) break;
      const before = Number(ancestor.cost ?? 0);
      const after = before + amount;
      await runs().updateOne(String(ancestor.id), { cost: after });
      const owner = String(ancestor.agent ?? '');
      if (owner && !meteredAgents.has(owner)) {
        meteredAgents.add(owner);
        const row = await controlOf(orm, owner);
        const shared = totalRelation && childTotalKey != null && idKey(childTotalKey) === idKey(row[totalRelation.column]);
        await charge(owner, row, amount, shared || !canCharge ? { before, after } : undefined);
      }
      parent = parentOf(ancestor);
    }
  };

  return { controlOf, standing, meterUsage };
}
