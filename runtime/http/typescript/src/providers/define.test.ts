import { describe, expect, test } from 'bun:test';
import type { ChannelAdapter } from './channel';
import { checkProviderInstance, checkProviderPackage, defineProvider, ProviderContractError } from './define';

describe('channelKind in defineProvider and checkProviderPackage', () => {
  const makeChannel = (kind: string): ChannelAdapter => ({
    kind,
    send: async () => ({ providerMessageId: '1', state: 'sent' }),
    health: async () => ({ ok: true }),
  });

  test('validates channelKind in defineProvider', () => {
    const ok = defineProvider({
      name: 'mail-relay',
      implements: 'channel',
      channelKind: 'email',
      create: () => makeChannel('email'),
    });
    expect(ok.channelKind).toBe('email');

    expect(() =>
      defineProvider({
        name: 'box',
        implements: 'sandbox',
        channelKind: 'email',
        create: () => ({}) as never,
      }),
    ).toThrow('channelKind is only valid on a channel provider');

    expect(() =>
      defineProvider({
        name: 'inbox',
        implements: 'channel',
        channelKind: 'inapp',
        create: () => makeChannel('inapp'),
      }),
    ).toThrow('inapp is the built-in inbox');

    expect(() =>
      defineProvider({
        name: 'mail-relay',
        implements: 'channel',
        channelKind: 'Email',
        create: () => makeChannel('Email'),
      }),
    ).toThrow(ProviderContractError);

    expect(() =>
      defineProvider({
        name: 'mail-relay',
        implements: 'channel',
        channelKind: '',
        create: () => makeChannel(''),
      }),
    ).toThrow(ProviderContractError);
  });

  test('checkProviderPackage and checkProviderInstance hold manifest, definition, and instance channelKind in step', () => {
    const definition = defineProvider({
      name: 'mail-relay',
      implements: 'channel',
      channelKind: 'email',
      create: () => makeChannel('email'),
    });
    const manifest = { name: 'mail-relay', implements: 'channel', channelKind: 'email' };
    const emailInstance = makeChannel('email');
    const smsInstance = makeChannel('sms');

    checkProviderPackage({ superschematic: { provider: manifest } }, definition, emailInstance);
    expect(checkProviderInstance(definition, emailInstance)).toEqual(['send', 'health']);

    // Manifest channelKind mismatch
    expect(() =>
      checkProviderPackage({ superschematic: { provider: { ...manifest, channelKind: 'sms' } } }, definition),
    ).toThrow('channelKind');
    expect(() =>
      checkProviderPackage({ superschematic: { provider: { name: 'mail-relay', implements: 'channel' } } }, definition),
    ).toThrow('channelKind');

    // Instance kind mismatch
    expect(() =>
      checkProviderPackage({ superschematic: { provider: manifest } }, definition, smsInstance),
    ).toThrow('declares channelKind "email", and the provider has kind "sms"');
    expect(() => checkProviderInstance(definition, smsInstance)).toThrow(ProviderContractError);
  });
});
