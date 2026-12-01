// A stub email channel adapter: it stands where a mail relay's adapter
// would, so the tracker runs the notifier with no relay to sign up for.
// send reaches no mailbox: it answers the message delivered at once, under
// an id of its own, so the delivery row the notifier writes shows the stub
// had it. It imports nothing; the shapes are the runtime's ChannelAdapter's,
// which the server's providers.ts checks it against when it starts.

interface OutboundMessage {
  readonly to: string;
  readonly body: string;
  readonly idempotencyKey?: string;
}

let sent = 0;

const stubMail = Object.freeze({
  name: 'stub-mail',
  implements: 'channel' as const,
  role: ['messages.relay'],
  create() {
    return {
      kind: 'email',
      async send(message: OutboundMessage) {
        sent += 1;
        return { providerMessageId: `stub-${message.idempotencyKey ?? sent}`, state: 'delivered' as const };
      },
      async health() {
        return { ok: true };
      },
    };
  },
});

export default stubMail;
