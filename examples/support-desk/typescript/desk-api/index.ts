// The implementation of desk-api. The build serves everything else the API
// has (its table operations, a ticket's transitions, sign-in, users and
// roles), so this holds what no declaration says: solving a ticket, reading
// the report, and the import job. It opens no connection, writes no SQL and
// checks no permission: deps.orm is the database, as the caller, and the
// route's @requirePermission has run.
import type { Constructor, JobsConstructor } from '@desk/desk-api-api';
import { importHelpdesk } from './import-helpdesk.ts';
import { reports } from './reports.ts';
import { tickets } from './tickets.ts';

export const create: Constructor = deps => ({
  reports: reports(deps),
  tickets: tickets(deps),
});

export const createJobs: JobsConstructor = deps => ({
  importHelpdesk: () => importHelpdesk(deps),
});
