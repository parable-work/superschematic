// All of the tracker's hand-written code. Every route but one, every MCP
// tool, sign-in, the inbox, search, the calendar, files, and the workers
// that run the rules, the notifier and the search index are the generated
// server's. What is the app's is here: one operation, and the handlers
// that hand a change of a row to the notifier.

import { notFound } from '@superschematic/http-runtime';
import { processPendingFiles } from '@tracker/tracker-api-api';
import type { Constructor, JobsConstructor, RuntimeOptionsConstructor, WorkersConstructor } from '@tracker/tracker-api-api';

export const create: Constructor = deps => ({
  labels: {
    // Folds a label into another. The TypeScript generator refuses a merge
    // @tableOperation, so this one is the repository's mergeInto by hand.
    async mergeLabel({ id, into }) {
      await deps.orm.label.mergeInto({ from: id, into });
      const kept = await deps.orm.label.findOne({ id: { eq: into } });
      if (!kept) throw notFound(`no label ${into}`);
      return { id: kept.id, name: kept.name, color: kept.color, description: kept.description, teamId: kept.teamId };
    },
  },
});

// The file processor reads an issue's files from the bucket they are in.
export const createRuntimeOptions: RuntimeOptionsConstructor = deps => ({
  files: { bucket: deps.trackerFiles },
});

// The file processor's pass over the files uploaded since its last run.
export const createJobs: JobsConstructor = deps => ({
  processFiles: async () => void (await processPendingFiles(deps, await createRuntimeOptions(deps))),
});

export const createWorkers: WorkersConstructor = deps => {
  const sys = deps.orm.asSystem();
  // A table's own event: the notifier reads its payload from the row.
  const raise = (kind: string) => (message: { issueId: string }) =>
    sys.transaction(tx => deps.notifier.raise(tx, { table: 'Issue', key: message.issueId, kind })).then(() => undefined);
  // A behavior's event, as its worker hands it over.
  const comments = (kind: string) => (event: { key: string; payload: unknown }, tx: unknown) =>
    deps.notifier.fromBehaviorEvent(tx, 'Issue', 'comments', { kind, key: event.key, payload: event.payload }).then(() => undefined);
  return {
    raiseAssigned: raise('issue.assigned'),
    raiseMoved: raise('issue.statusChanged'),
    issueRulesCommentsMentioned: comments('mentioned'),
    issueRulesCommentsReplied: comments('replied'),
    hearCleared: message => sys.transaction(tx => deps.notifier.cleared(tx, message)).then(() => undefined),
    async releaseFiles(message) {
      await sys.attachments.release(message, { bucket: deps.trackerFiles });
    },
  };
};
