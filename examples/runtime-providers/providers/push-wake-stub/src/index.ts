// Local stub mobile push wake channel adapter (D159, #932). Records every
// outbound blind wake signal in memory without contacting APNs or FCM, and
// optionally marks configured device handles as invalid so tests and local
// stacks can exercise automatic device revocation and channel fallthrough.
import { defineProvider, type ChannelAdapter, type OutboundWake } from '@superschematic/http-runtime/providers';

/** Options for the local stub wake adapter. */
export interface PushWakeStubOptions {
  /** Sink that receives every outbound wake payload accepted by sendWake. */
  readonly wakes?: OutboundWake[];
}

/** Definition of the local blind push wake stub over options.wakes. */
export function pushWakeStub(options: PushWakeStubOptions = {}) {
  const recorded = options.wakes ?? [];
  let seq = 0;
  return defineProvider({
    name: 'push-wake-stub',
    implements: 'channel',
    channelKind: 'push',
    config: {
      INVALID_TOKENS: {
        optional: true,
        description: 'Comma-separated device handles treated as unregistered (tokenInvalid: true).',
      },
    },
    create(settings): ChannelAdapter {
      const invalidRaw = settings.optionalText('INVALID_TOKENS') ?? '';
      const invalid = new Set(
        invalidRaw
          .split(',')
          .map((part: string) => part.trim())
          .filter(Boolean),
      );
      return {
        kind: 'push',
        deliveryMode: 'wake',
        async sendWake(wake) {
          recorded.push({ ...wake });
          if (invalid.has(wake.deviceHandle)) {
            return { providerMessageId: '', state: 'failed', tokenInvalid: true };
          }
          seq += 1;
          return { providerMessageId: `stub-wake-${seq}`, state: 'sent' };
        },
        async health() {
          return { ok: true };
        },
      };
    },
  });
}

/** Default definition a server links for local development. */
export default pushWakeStub();
