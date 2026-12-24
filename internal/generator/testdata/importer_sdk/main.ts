import { ImportExisting } from '@schemas/fixture-importer-api-types';
import type { ImportView } from '@schemas/fixture-importer-api-types';
import { ApiError, FixtureImporterApiSDK } from './index';

// Bun runs this file.
declare const Bun: { env: { IMPORTER_URL: string } };

const sdk = new FixtureImporterApiSDK({ baseUrl: Bun.env.IMPORTER_URL, auth: { token: 'a-token' } });
const people = (name: string) => ({ file: new File(['Email,name\nann@example.com,Aé\n'], name, { type: 'text/csv' }) });
const said = (run: ImportView) =>
  `${run.state} ${run.fileName}, ${run.lineCount} lines: ${run.created} ${run.updated} ${run.skipped} ${run.refused}`;

const run = await sdk.contactImports.start(
  { columns: { Email: 'handle', Notes: null }, existing: ImportExisting.Skip, dryRun: true },
  people('people.csv'),
  { idempotencyKey: 'file-7' }
);
console.log(`started: ${said(run)}, ignores ${JSON.stringify(run.ignoredColumns)}`);
console.log(`again: ${said(await sdk.contactImports.start({}, people('people.csv')))}`);
try {
  await sdk.contactImports.start({}, people('service.csv'));
} catch (error) {
  if (!(error instanceof ApiError)) {
    throw error;
  }
  console.log(`refused: ${error.statusCode} ${error.code}`);
}

const id = `${run.id}`;
console.log(`read: ${said(await sdk.contactImports.get(id))}`);
const page = await sdk.contactImports.listLines(id, { filter: { outcome: 'refused' } });
const line = page.items[0];
console.log(`line: ${line.line} ${line.outcome} ${line.status} ${line.code} ${JSON.stringify(line.errors)}`);
const outcomes: string[] = [];
for await (const each of sdk.contactImports.exportLines(id)) {
  outcomes.push(`${each.line} ${each.outcome}`);
}
console.log(`lines: ${outcomes.join(', ')}`);
const cancelled = await sdk.contactImports.cancel(id);
console.log(`cancelled: ${cancelled.state}`);
