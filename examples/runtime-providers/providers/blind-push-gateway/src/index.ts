// Blind push gateway HTTP client channel adapter (D159, #932).
//
// Sends only opaque wake signals (POST <URL>/v1/wake) authenticated by a
// capability bearer token so self-hosted app servers never hold APNs or FCM
// private signing keys and the push gateway never sees plaintext notice
// content, titles, bodies, table names, or record keys.
import { defineProvider, type ChannelAdapter } from '@superschematic/http-runtime/providers';

/** How the adapter reaches the blind push gateway; globalThis.fetch by default. */
export interface BlindPushGatewayOptions {
  readonly fetch?: typeof fetch;
}

/** Definition of the blind push gateway client over options.fetch. */
export function blindPushGateway(options: BlindPushGatewayOptions = {}) {
  return defineProvider({
    name: 'blind-push-gateway',
    implements: 'channel',
    channelKind: 'push',
    config: {
      URL: { description: 'Base URL of the stateless blind push gateway (for example, a shared APNs/FCM distributor).' },
      TOKEN: { secret: true, description: 'Capability bearer token authenticating POST /v1/wake requests to the gateway.' },
    },
    create(settings): ChannelAdapter {
      const base = settings.text('URL').replace(/\/+$/u, '');
      const token = settings.secret('TOKEN');
      const call = options.fetch ?? globalThis.fetch;
      const auth = () => `Bearer ${token.reveal()}`;
      return {
        kind: 'push',
        deliveryMode: 'wake',
        async sendWake(wake) {
          const payload: Record<string, unknown> = {
            deviceHandle: wake.deviceHandle,
            platform: wake.platform,
            wakeId: wake.wakeId,
            priority: wake.priority,
          };
          if (wake.badge !== undefined) payload.badge = wake.badge;
          if (wake.idempotencyKey !== undefined) payload.idempotencyKey = wake.idempotencyKey;

          const headers: Record<string, string> = {
            authorization: auth(),
            'content-type': 'application/json',
          };
          if (wake.idempotencyKey) headers['idempotency-key'] = wake.idempotencyKey;

          const response = await call(`${base}/v1/wake`, {
            method: 'POST',
            headers,
            body: JSON.stringify(payload),
          });
          if (response.status === 410) {
            return { providerMessageId: '', state: 'failed', tokenInvalid: true };
          }
          if (!response.ok) {
            throw new Error(`blind-push-gateway: gateway answered ${response.status}`);
          }
          const body = (await response.json()) as { id?: string; tokenInvalid?: boolean };
          if (body.tokenInvalid) {
            return { providerMessageId: body.id ?? '', state: 'failed', tokenInvalid: true };
          }
          return { providerMessageId: body.id ?? wake.wakeId, state: 'sent' };
        },
        async health() {
          const response = await call(`${base}/v1/health`, {
            headers: { authorization: auth() },
          });
          return response.ok ? { ok: true } : { ok: false, detail: `gateway answered ${response.status}` };
        },
      };
    },
  });
}

/** Default definition a server links over the platform's fetch. */
export default blindPushGateway();
