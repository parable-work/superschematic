import { describe, expect, test } from 'bun:test';
import {
  ActionValidationError,
  MemoryEphemeralSecretStore,
  createAes256GcmJsonBox,
  createEncryptedEphemeralSecretStore,
  detectCardBrand,
  luhnCheck,
  parseFieldScopedRef,
  validateActionSpec,
  validatePaymentCardSubmission,
  type CiphertextBackend,
} from './agent-actions.js';
import { InjectionError, applyInjection } from './providers/credentials.js';
import { SecretValue } from './secret.js';

function createMemoryCiphertextBackend(): CiphertextBackend & { readonly store: Map<string, string> } {
  const store = new Map<string, string>();
  return {
    store,
    async put(key, value) {
      store.set(key, value);
    },
    async get(key) {
      return store.get(key) ?? null;
    },
    async delete(key) {
      store.delete(key);
    },
    async listKeys(prefix) {
      return [...store.keys()].filter(k => k.startsWith(prefix));
    },
  };
}

describe('WS5: payment_card block validation, Luhn/expiry/CVV checks, and multi-field EphemeralSecretStore', () => {
  test('validateActionSpec validates payment_card blocks and rejects HTML/unknown fields/bad sites', () => {
    const valid = validateActionSpec({
      context: { reason: 'Collect card for checkout' },
      blocks: [
        {
          id: 'card_1',
          type: 'payment_card',
          label: 'Payment Card',
          site: 'https://www.amctheatres.com',
          allowSaveToVault: true,
          defaultSaveToVault: false,
          existingCardRef: 'op://Personal/Card',
          collectCardholderName: true,
          collectBillingPostalCode: true,
          required: true,
        },
      ],
    });
    expect(valid.blocks[0]).toMatchObject({
      id: 'card_1',
      type: 'payment_card',
      site: 'https://www.amctheatres.com',
      allowSaveToVault: true,
    });

    // Rejects unknown keys
    expect(() =>
      validateActionSpec({
        context: { reason: 'Card' },
        blocks: [{ id: 'c1', type: 'payment_card', label: 'Card', unknownProp: 'nope' }],
      })
    ).toThrow(ActionValidationError);

    // Rejects HTML injection in label
    expect(() =>
      validateActionSpec({
        context: { reason: 'Card' },
        blocks: [{ id: 'c1', type: 'payment_card', label: '<script>alert(1)</script>' }],
      })
    ).toThrow(ActionValidationError);

    // Rejects malformed site protocol
    expect(() =>
      validateActionSpec({
        context: { reason: 'Card' },
        blocks: [{ id: 'c1', type: 'payment_card', label: 'Card', site: 'javascript:alert(1)' }],
      })
    ).toThrow(ActionValidationError);
  });

  test('validatePaymentCardSubmission enforces Luhn, expiry, CVV, and brand detection', () => {
    const now = new Date('2026-12-03T12:00:00Z');
    expect(luhnCheck('4111111111111111')).toBe(true);
    expect(luhnCheck('4111111111111112')).toBe(false);
    expect(detectCardBrand('4111111111111111')).toBe('visa');
    expect(detectCardBrand('5555555555554444')).toBe('mastercard');
    expect(detectCardBrand('378282246310005')).toBe('amex');

    const ok = validatePaymentCardSubmission(
      {
        number: '4111 1111-1111 1111',
        expMonth: 8,
        expYear: 2029,
        cvv: '424',
        cardholder: 'Alice Smith',
        postalCode: '10001',
        saveToVault: true,
      },
      now
    );
    expect(ok).toEqual({
      digits: '4111111111111111',
      brand: 'visa',
      last4: '1111',
      expMonth: 8,
      expYear: 2029,
      expiry: '08/29',
      expiryMMYYYY: '08/2029',
      cvv: '424',
      cardholder: 'Alice Smith',
      postalCode: '10001',
      saveToVault: true,
    });

    // Invalid Luhn
    expect(() =>
      validatePaymentCardSubmission({ number: '4111111111111112', expMonth: 8, expYear: 2029, cvv: '424' }, now)
    ).toThrow(ActionValidationError);

    // Expired card (Nov 2026 when now is Dec 2026)
    expect(() =>
      validatePaymentCardSubmission({ number: '4111111111111111', expMonth: 11, expYear: 2026, cvv: '424' }, now)
    ).toThrow(ActionValidationError);

    // Current month (Dec 2026) is still valid through end of month
    expect(
      validatePaymentCardSubmission({ number: '4111111111111111', expMonth: 12, expYear: 2026, cvv: '424' }, now).expiry
    ).toBe('12/26');

    // Bad CVV (2 digits or non-numeric)
    expect(() =>
      validatePaymentCardSubmission({ number: '4111111111111111', expMonth: 8, expYear: 2029, cvv: '12' }, now)
    ).toThrow(ActionValidationError);
    expect(() =>
      validatePaymentCardSubmission({ number: '4111111111111111', expMonth: 8, expYear: 2029, cvv: 'abc' }, now)
    ).toThrow(ActionValidationError);

    // Bad expMonth / non-4-digit expYear
    expect(() =>
      validatePaymentCardSubmission({ number: '4111111111111111', expMonth: 13, expYear: 2029, cvv: '424' }, now)
    ).toThrow(ActionValidationError);
    expect(() =>
      validatePaymentCardSubmission({ number: '4111111111111111', expMonth: 8, expYear: 29, cvv: '424' }, now)
    ).toThrow(ActionValidationError);

    expect(parseFieldScopedRef('ephemeral://act-1/card#number')).toEqual({
      baseRef: 'ephemeral://act-1/card',
      field: 'number',
    });
    expect(parseFieldScopedRef('op://Vault/Card#cvv')).toEqual({
      baseRef: 'op://Vault/Card',
      field: 'cvv',
    });
    expect(parseFieldScopedRef('op://Vault/Card')).toEqual({
      baseRef: 'op://Vault/Card',
    });
  });

  test('MemoryEphemeralSecretStore & createEncryptedEphemeralSecretStore consume #<field> independently one-shot and wipe remaining fields', async () => {
    const key = globalThis.crypto.getRandomValues(new Uint8Array(32));
    const backend = createMemoryCiphertextBackend();
    const stores = [
      { name: 'memory', store: new MemoryEphemeralSecretStore({ key }) },
      { name: 'encrypted-shared', store: createEncryptedEphemeralSecretStore({ backend, key }) },
    ];

    const now = new Date('2026-12-03T12:00:00Z');
    const expiresAt = new Date('2026-12-03T12:15:00Z');

    for (const { store } of stores) {
      const refs = await store.putBundle!({
        runId: 'run-1',
        actionId: 'act-1',
        blockId: 'card',
        kind: 'card',
        site: 'https://www.amctheatres.com',
        expiresAt,
        fields: {
          number: new SecretValue('4111111111111111'),
          expMonth: new SecretValue('08'),
          expYear: new SecretValue('2029'),
          cvv: new SecretValue('424'),
          postalCode: new SecretValue('10001'),
        },
      });
      expect(refs.map(r => r.ref)).toEqual([
        'ephemeral://act-1/card#number',
        'ephemeral://act-1/card#expMonth',
        'ephemeral://act-1/card#expYear',
        'ephemeral://act-1/card#cvv',
        'ephemeral://act-1/card#postalCode',
      ]);

      // Verify ciphertext backend never stores raw PAN/CVV in plaintext.
      // The random base64 `iv`/`ct` strings can contain a short value like the
      // CVV by chance, so short secrets are only substring-checked against the
      // deterministic metadata fields; every string value must still differ
      // from every secret.
      if (store === stores[1]!.store) {
        const records = [...backend.store.values()];
        expect(records).toHaveLength(5);
        expect(records.join('\n')).not.toContain('4111111111111111');
        const secrets = ['4111111111111111', '08', '2029', '424', '10001'];
        for (const record of records) {
          const envelope = JSON.parse(record) as Record<string, unknown>;
          expect(typeof envelope.ct).toBe('string');
          for (const [prop, value] of Object.entries(envelope)) {
            if (typeof value !== 'string') continue;
            expect(secrets).not.toContain(value);
            if (prop === 'iv' || prop === 'ct') continue;
            expect(value).not.toContain('4111111111111111');
            expect(value).not.toContain('424');
          }
        }
      }

      // Wrong site is rejected WITHOUT consuming the secret.
      await expect(
        store.consume(
          'ephemeral://act-1/card#number',
          'run-1',
          { kind: 'fill', site: 'https://evil.example', selector: '#cc', field: 'number' },
          now
        )
      ).rejects.toThrow(InjectionError);

      // Consume #number, #expMonth, #expYear, #cvv independently.
      const filled: Record<string, string> = {};
      for (const [field, expected] of [
        ['number', '4111111111111111'],
        ['expMonth', '08'],
        ['expYear', '2029'],
        ['cvv', '424'],
      ] as const) {
        const inj = await store.consume(
          `ephemeral://act-1/card#${field}`,
          'run-1',
          { kind: 'fill', site: 'https://www.amctheatres.com', selector: `#${field}`, field },
          now
        );
        await applyInjection(
          inj,
          {
            fill: (_sel, val) => {
              filled[field] = val;
            },
            setHeader() {},
          },
          { kind: 'fill', site: 'https://www.amctheatres.com', selector: `#${field}`, field }
        );
        expect(filled[field]).toBe(expected);
      }

      // Second consume of #number MUST fail (strictly one-shot).
      await expect(
        store.consume(
          'ephemeral://act-1/card#number',
          'run-1',
          { kind: 'fill', site: 'https://www.amctheatres.com', selector: '#number', field: 'number' },
          now
        )
      ).rejects.toThrow(InjectionError);

      // Unconsumed #postalCode is still active until wipeBundle / wipeRun deletes it.
      const remaining = await store.listForRun('run-1', now);
      expect(remaining.map(r => r.ref)).toEqual(['ephemeral://act-1/card#postalCode']);

      await store.wipeBundle!('act-1', 'card');
      expect(await store.listForRun('run-1', now)).toEqual([]);
      expect(await store.hasActiveForRun('run-1', now)).toBe(false);
      await expect(
        store.consume(
          'ephemeral://act-1/card#postalCode',
          'run-1',
          { kind: 'fill', site: 'https://www.amctheatres.com', selector: '#zip', field: 'postalCode' },
          now
        )
      ).rejects.toThrow(InjectionError);
    }
  });

  test('createAes256GcmJsonBox encrypts/decrypts JSON and rejects tampered ciphertext', async () => {
    const key = globalThis.crypto.getRandomValues(new Uint8Array(32));
    const box = createAes256GcmJsonBox(key);
    const payload = { cookies: [{ name: 'sid', value: 'super-secret-session' }], origins: [] };
    const encrypted = await box.encrypt(payload);
    expect(encrypted).not.toContain('super-secret-session');
    expect(await box.decrypt(encrypted)).toEqual(payload);

    const parsed = JSON.parse(encrypted) as { v: number; iv: string; ct: string };
    const tampered = JSON.stringify({ ...parsed, ct: parsed.ct.slice(0, -2) + (parsed.ct.endsWith('AA') ? 'BB' : 'AA') });
    await expect(box.decrypt(tampered)).rejects.toThrow();
  });
});

describe('ephemeral store contract', () => {
  for (const kind of ['memory', 'shared']) {
    test(`${kind} checks pins before a one-shot claim and expires at the boundary`, async () => {
      const backend = createMemoryCiphertextBackend();
      const store = kind === 'memory'
        ? new MemoryEphemeralSecretStore()
        : createEncryptedEphemeralSecretStore({ key: new Uint8Array(32), backend });
      const now = new Date();
      const expiresAt = new Date(now.getTime() + 30_000);
      const pins = { actionId: 'a/b', blockId: 'b#c', kind: 'secret', site: 'example.org', header: 'X-Test', selector: '#field' } as const;
      const input = { ...pins, runId: 'r', value: 'test-only-value', expiresAt };
      const ref = await store.seal(input);
      expect(ref).toEqual({ ...pins, expiresAt: expiresAt.toISOString(), ref: 'ephemeral://a%2Fb/b%23c' });
      expect([...backend.store.values()].join('')).not.toContain(input.value);
      const target = { kind: 'header', site: 'https://example.org', name: 'x-test' } as const;
      await expect(store.consume(ref.ref, 'other', target, now)).rejects.toThrow(InjectionError);
      await expect(store.consume(ref.ref, 'r', { ...target, name: 'x-other' }, now)).rejects.toThrow(/header/);
      await expect(store.consume(ref.ref, 'r', { kind: 'fill', site: target.site, selector: '#other' }, now)).rejects.toThrow(/selector/);
      expect(await store.listForRun('r', now)).toEqual([ref]);
      const consume = () => store.consume(ref.ref, 'r', target, now);
      const results = await Promise.allSettled([consume(), consume()]);
      expect(results.filter(r => r.status === 'fulfilled')).toHaveLength(1);
      expect(await store.listForRun('r', now)).toEqual([]);
      await store.seal(input);
      await expect(store.consume(ref.ref, 'r', target, expiresAt)).rejects.toThrow(/expired/);
      expect(await store.hasActiveForRun('r', now)).toBe(false);
      expect(backend.store.size).toBe(0);
    });
  }
});
