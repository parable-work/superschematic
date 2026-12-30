import { WebhookDeliveryState } from '@schemas/fixture-webhook-endpoints-api-types';
import { FixtureWebhookEndpointsApiSDK } from './index';

// Bun runs this file.
declare const Bun: { env: { WEBHOOK_ENDPOINTS_URL: string } };

const sdk = new FixtureWebhookEndpointsApiSDK({ baseUrl: Bun.env.WEBHOOK_ENDPOINTS_URL });

const events = await sdk.webhooks.listWebhookEvents();
console.log(`events: ${events.map((event) => event.name).join(' ')}`);

const made = await sdk.webhooks.createWebhookEndpoint({
  event: 'ticket.changed',
  url: 'https://hooks.example.com/tickets',
  filter: { status: 'open' },
});
const id = made.endpoint.id as unknown as string;
console.log(`created: ${made.endpoint.status} ${made.endpoint.mine} ${made.secret}`);

const rotated = await sdk.webhooks.rotateWebhookEndpointSecret(id, { overlapSeconds: 60 });
console.log(`rotated: ${rotated.secret}`);

const page = await sdk.webhooks.listWebhookDeliveries(id, { state: WebhookDeliveryState.Dead, limit: 1 });
const delivery = page.items[0]!;
console.log(`dead: ${delivery.eventId} ${delivery.attempts} ${delivery.state} next ${page.next}`);

const again = await sdk.webhooks.redeliverWebhookDelivery(id, delivery.id as unknown as string);
console.log(`redelivered: ${again.eventId} ${again.state}`);

console.log(`deleted: ${await sdk.webhooks.deleteWebhookEndpoint(id)}`);
