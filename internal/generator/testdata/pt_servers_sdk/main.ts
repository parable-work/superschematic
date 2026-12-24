import { FixturePtServersApiSDK } from './index';

// Bun runs this file.
declare const Bun: { env: { BATCH_OP_URL: string } };

const row = '018f0000-0000-7000-8000-000000000001';
const sdk = new FixturePtServersApiSDK({ baseUrl: Bun.env.BATCH_OP_URL });

for (const input of [{}, { parent: undefined }, { parent: null }, { parent: 'p1' }]) {
  console.log((await sdk.page.tree.moveTo(row, input)).position);
}
