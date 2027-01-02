// Type-only exports disappear from the runtime parity check. Check the
// rules adapter names that used to be missing from one database entry.
import type * as D1 from './d1.js';
import type * as Postgres from './postgres.js';
import type * as Orm from './orm.js';
import type * as Rules from './rules.js';

// A type-only star export must not shadow an actual runtime binding.
type ExposesShared<Entry> = Entry extends typeof import('./shared-entry.js') ? true : false;
type Same<A, B> = [A, B] extends [B, A] ? true : false;
type Holds<T extends readonly true[]> = T;
export type Covered = Holds<[
  ExposesShared<typeof D1>,
  ExposesShared<typeof Postgres>,
  Same<D1.BehaviorChanges, Postgres.BehaviorChanges>,
  Same<D1.BehaviorDeadlines, Postgres.BehaviorDeadlines>,
  Same<D1.BehaviorEvents, Postgres.BehaviorEvents>,
  Same<D1.CoreRow, Postgres.CoreRow>,
  Same<D1.PermissionsLookup, Postgres.PermissionsLookup>,
  Same<D1.PermissionsLookupRequest, Postgres.PermissionsLookupRequest>,
  Same<D1.RulesCallOptions, Postgres.RulesCallOptions>,
  Same<D1.RulesTableCallOptions, Postgres.RulesTableCallOptions>,
  Same<D1.RunChangeOptions, Postgres.RunChangeOptions>,
  Same<D1.RunDeadlineOptions, Postgres.RunDeadlineOptions>,
  Same<D1.RunEventOptions, Postgres.RunEventOptions>,
  Same<D1.TableOperations<{}>, Postgres.TableOperations<{}>>,
  Same<D1.UseOperations<{}>, Postgres.UseOperations<{}>>,
  Same<D1.UseView<'state'>, Postgres.UseView<'state'>>,
  Same<D1.WithoutUpserts<{}>, Postgres.WithoutUpserts<{}>>,
  // The same name historically refers to two different public types.
  Same<D1.CreateOptions, Rules.CreateOptions>,
  Same<Postgres.CreateOptions, Orm.CreateOptions>,
]>;
