// A channel adapter that sends nowhere, for ts-tasks' notifier (#1106). It
// imports nothing, so the generated server links it from this directory as
// it is: the definition is the shape defineProvider checks.
export default {
  name: 'ts-tasks-channel',
  implements: 'channel' as const,
  channelKind: 'nowhere',
  config: {},
  create: () => ({
    kind: 'nowhere',
    send: async () => ({ providerMessageId: 'nowhere-1', state: 'sent' as const }),
    health: async () => ({ ok: true }),
  }),
};
