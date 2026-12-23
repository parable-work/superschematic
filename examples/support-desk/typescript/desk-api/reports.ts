import type { Deps, ReportsImplementation } from '@desk/desk-api-api';

const DAY_MS = 24 * 60 * 60 * 1000;

export function reports(deps: Deps): ReportsImplementation {
  return {
    // The declared query's rows are the view's, so there is nothing to map.
    // It runs as the caller: a private ticket counts for its opener alone.
    customerLoad: ({ days }) => deps.orm.queries.customerLoad({ since: new Date(Date.now() - days * DAY_MS), limit: 50 }),
  };
}
