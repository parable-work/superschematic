import { parseHelpdeskExportFromJSON, parseHelpdeskExportJsonNonStrict } from '@desk/desk-api-types';
import type { Deps } from '@desk/desk-api-api';

/**
 * The job ImportHelpdesk: copies the old helpdesk's customers and tickets.
 *
 * asSystem: a job has no caller, so it says that it acts for the app, past
 * every row's audience.
 */
export async function importHelpdesk(deps: Deps): Promise<void> {
  const url = deps.config.HELPDESK_EXPORT_URL;
  if (!url) {
    deps.logger.info('HELPDESK_EXPORT_URL is unset: nothing to import');
    return;
  }
  // The one fetch in the project: the old helpdesk has no generated SDK.
  const response = await fetch(url, { signal: AbortSignal.timeout(30_000) });
  if (!response.ok) throw new Error(`the helpdesk's export answered ${response.status}`);
  // The generated parsers stand between its answer and the desk. The first
  // checks it against HelpdeskExport, and lets a field we do not read pass
  // (NonStrict); the second turns its times, which are text in JSON, into
  // Dates.
  const source = parseHelpdeskExportFromJSON(parseHelpdeskExportJsonNonStrict(await response.text()));

  const orm = deps.orm.asSystem();

  // One statement for every customer. onlyIfChanged leaves a row that
  // already holds these values alone, so a run that finds nothing new writes
  // nothing and moves no updatedAt.
  const customers = await orm.customer.upsertMany(source.customers, ['email'], ['name', 'company'], { onlyIfChanged: true });
  const customerIds = new Map(customers.map(({ row }) => [row.email, row.id]));

  // A ticket is copied once: from then on the desk's own is the true one.
  // findMany answers 100 rows unless it is told how many.
  const numbers = source.tickets.map(ticket => ticket.number);
  const imported = await orm.ticket.findMany({ importRef: { in: numbers } }, { limit: Math.max(numbers.length, 1), count: false });
  const known = new Set(imported.rows.map(ticket => ticket.importRef));

  // A ticket keeps the times it had. import takes them, from a caller that
  // holds the permission desk-db's importPermission names; no route does.
  const importer = orm.withBehaviorCaller({ subject: 'desk-api/ImportHelpdesk', permissions: ['desk.import'] });
  let created = 0;
  for (const ticket of source.tickets) {
    if (known.has(ticket.number)) continue;
    const customerId = customerIds.get(ticket.customerEmail);
    if (!customerId) {
      deps.logger.warn('a ticket names a customer the export does not hold', { ticket: ticket.number });
      continue;
    }
    await importer.ticket.createOne(
      { customerId, subject: ticket.subject, body: ticket.body, priority: ticket.priority, importRef: ticket.number },
      { import: { createdAt: ticket.createdAt, updatedAt: ticket.updatedAt } }
    );
    created += 1;
  }
  deps.logger.info('imported', {
    customersWritten: customers.filter(({ status }) => status !== 'unchanged').length,
    ticketsCreated: created
  });
}
