import { Channel } from '@schemas/fixture-enum-part-api-types';
import { FixtureEnumPartApiSDK } from './index';

// Bun runs this file.
declare const Bun: { env: { PART_URL: string } };

const sdk = new FixtureEnumPartApiSDK({ baseUrl: Bun.env.PART_URL });
for (const query of [{ must: Channel.Push }, { must: Channel.Letter }, { must: Channel.Email, again: Channel.Letter }]) {
  try {
    const view = await sdk.notices.byChannel(Channel.Push, query);
    console.log(`sent: ${view.channel}`);
  } catch (error) {
    console.log(`refused: ${JSON.stringify((error as { errors?: unknown }).errors)}`);
  }
}
