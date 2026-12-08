/*
A hand-written operation of fixture-graph-api's (#1033), staged in the
generated package before it is type-checked
(TestGeneratedGraphTransactionEndToEnd), so the types hold what it does: it
takes the API's Deps, whose graphs holds the Recipe graph's facade, and in
one transaction of the database's repositories it retitles the recipe, a
table write, and saves and commits a note on a change set of the recipe's
graph, a graph write. Its caller says which of the two is to fail, so
graph_transaction_runtime.test.ts can check that neither is kept without
the other.
*/
import type { Note } from '@schemas/fixture-version-graph-db-types';
import type { Deps } from './deps';

/** What publishNote takes. */
export interface PublishNote {
  /** The caller, whom the graph's writes and the table's record. */
  readonly actor: string;
  /** The recipe to retitle, and its new title. */
  readonly recipe: string;
  readonly title: string;
  /** The change set to write, at the version the caller read, and the note's body. */
  readonly ref: string;
  readonly version: number;
  readonly body: string;
  /** The table write runs first, or the graph's. */
  readonly first: 'table' | 'graph';
}

/** What publishNote answers: the commit it wrote and the change set's version after it. */
export interface PublishedNote {
  readonly commit: string;
  readonly version: number;
}

/**
 * Retitles a recipe and commits a note to a change set of its graph, in
 * one transaction: both are kept, or neither. The table write fails with
 * the repositories' NotFoundError for a recipe that is not there, and the
 * graph's with its VersionConflictError for a version the ref has moved
 * past; either rolls the transaction back.
 */
export function publishNote(deps: Deps, args: PublishNote): Promise<PublishedNote> {
  return deps.orm.withUser(args.actor).transaction(async tx => {
    // The graph in the repositories' transaction, writing as the caller.
    const graph = deps.graphs.recipe.withActor(args.actor).inTransaction(tx);
    const retitle = () => tx.recipe.updateOne(args.recipe as never, { title: args.title });
    const commit = async (): Promise<PublishedNote> => {
      const saved = await graph.save(args.ref, args.version, { note: { upsert: [{ body: args.body } as Note] } });
      const committed = await graph.commit(args.ref, saved.ref.version, { message: args.title });
      return { commit: committed.commit!.id, version: committed.ref.version };
    };
    if (args.first === 'table') {
      await retitle();
      return commit();
    }
    const published = await commit();
    await retitle();
    return published;
  });
}
