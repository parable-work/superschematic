/*
The import the API routes guide writes out (#820, option B), which
TestGeneratedBatchOpImport type-checks and runs, and
TestBatchOpImportRecipeIsTheGuides holds the guide's snippets to.
*/
import { badRequest, notFound } from '@superschematic/http-runtime';
import { enqueue } from '@superschematic/http-runtime/postgres';
import { contactsUploadedQueue } from '@schemas/fixture-batch-op-import-db-types/queues';
import type { Deps, Implementations, Workers } from './index';

/** How many lines one message holds: what one handler settles within the queue's lease. */
const LINES_PER_MESSAGE = 200;

/** The contact a line of the file names, or undefined for a line that names none. */
function contactOf(line: string): { handle: string; name: string } | undefined {
  try {
    const row = JSON.parse(line) as { handle?: unknown; name?: unknown } | null;
    if (typeof row?.handle !== 'string' || typeof row.name !== 'string') return undefined;
    return { handle: row.handle, name: row.name };
  } catch {
    return undefined;
  }
}

export function implementations(deps: Deps): Implementations {
  return {
    contact: {
      importContacts: async ({ files }, ctx) => {
        const lines = (await files.contacts.text()).split('\n').filter(line => line.trim() !== '');
        // Nothing is imported from a file that is not one of contacts.
        const unread = lines.findIndex(line => contactOf(line) === undefined);
        if (unread >= 0) throw badRequest(`Line ${unread + 1} of ${files.contacts.name} is not a contact`);
        const contactImport = await deps.orm.as(ctx.principal).transaction(async tx => {
          const created = await tx.contactImport.createOne({ lineCount: lines.length });
          for (let start = 0; start < lines.length; start += LINES_PER_MESSAGE) {
            await enqueue(tx, contactsUploadedQueue, {
              contactImportId: created.id,
              uploadedBy: created.createdBy,
              firstLine: start + 1,
              lines: lines.slice(start, start + LINES_PER_MESSAGE),
            });
          }
          return created;
        });
        return { id: contactImport.id, lineCount: contactImport.lineCount, settled: 0 };
      },
      getContactImport: async ({ id }) => {
        const contactImport = await deps.orm.contactImport.findOne({ id: { eq: id } });
        if (!contactImport) throw notFound('ContactImport not found');
        const { total } = await deps.orm.contactImportLine.findMany({ contactImportId: { eq: id } }, { limit: 1 });
        return { id, lineCount: contactImport.lineCount, settled: total };
      },
    },
  };
}

/** The problem of a line whose contact the database refused, or undefined for an error that is not the line's. */
function problemOf(error: unknown): string | undefined {
  const code = (error as { code?: unknown } | null)?.code;
  if (code === '23505') return 'a contact with that handle exists';
  // Another integrity constraint, or a value too long for its column.
  if (typeof code === 'string' && (code.startsWith('23') || code.startsWith('22'))) return 'the contact is not valid';
  return undefined;
}

export function workers(deps: Deps): Workers {
  return {
    importContacts: async (message, signal) => {
      const { contactImportId, firstLine } = message;
      // The contacts are made by whoever uploaded them.
      const orm = deps.orm.withUser(message.uploadedBy);
      for (const [index, text] of message.lines.entries()) {
        signal.throwIfAborted();
        const line = firstLine + index;
        const settled = await orm.contactImportLine.findOne({ contactImportId: { eq: contactImportId }, line: { eq: line } });
        if (settled) continue;
        try {
          // The contact and its line commit together, so a message handled
          // again makes no contact twice.
          await orm.transaction(async tx => {
            const contact = await tx.contact.createOne(contactOf(text)!);
            await tx.contactImportLine.createOne({ contactImportId, line, contactId: contact.id });
          });
        } catch (error) {
          const problem = problemOf(error);
          // Not the line's fault: the queue handles the message again.
          if (problem === undefined) throw error;
          await orm.contactImportLine.createOne({ contactImportId, line, problem });
        }
      }
    },
  };
}
