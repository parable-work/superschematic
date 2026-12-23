import { BatchOnError } from '@schemas/fixture-batch-op-api-types';
import type { IdentityUUID } from '@schemas/fixture-batch-op-api-types';
import { ApiError, FixtureBatchOpApiSDK, NetworkError } from './index';

// Bun runs this file.
declare const Bun: { env: { BATCH_OP_URL: string } };

const board = '018f0000-0000-7000-8000-00000000000a';
const ids = ['018f0000-0000-7000-8000-000000000001', '018f0000-0000-7000-8000-000000000002'] as unknown as IdentityUUID[];
const url = Bun.env.BATCH_OP_URL;
const sdk = new FixtureBatchOpApiSDK({ baseUrl: url });

for (const title of ['whole', 'fails', 'cut', 'dropped', 'refused']) {
  const said: string[] = [];
  try {
    for await (const task of sdk.tasks.exportTasks(board, { filter: { title }, sort: '-priority' })) {
      said.push(task.title);
    }
    said.push('.');
  } catch (error) {
    if (error instanceof ApiError) {
      said.push(error.statusCode === 403 ? `${error.code}` : `${error.code} ${error.statusCode} ${error.requestId}`);
    } else if (error instanceof NetworkError) {
      said.push('cut');
    } else {
      throw error;
    }
  }
  console.log(`${title}: ${said.join(' ')}`);
}

const had: string[] = [];
for await (const task of sdk.tasks.exportTasks(board, { filter: { title: 'left' }, sort: '-priority' })) {
  had.push(task.title);
  if (had.length === 2) {
    break;
  }
}
console.log(`left: ${had.join(' ')}, and the request ${await (await fetch(`${url}/left`)).text()}`);

const batch = await sdk.tasks.batchUpdateTask({ ids, input: { title: 'Renamed' }, onError: BatchOnError.Continue });
const [first, second] = batch.results;
console.log(
  `batch: ${first.ok ? 'ok' : 'refused'} ${first.value?.title}, ${second.problem?.code} ${second.problem?.status} ${JSON.stringify(second.problem?.detail)}`
);

try {
  await sdk.tasks.batchUpdateTask({ ids, input: { title: 'Renamed' } });
} catch (error) {
  if (!(error instanceof ApiError)) {
    throw error;
  }
  console.log(`aborted: ${error.code} ${JSON.stringify(error.response.details)}`);
}
