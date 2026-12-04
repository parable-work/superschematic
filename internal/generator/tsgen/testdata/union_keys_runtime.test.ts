/*
Runtime check of typescript.tagged_union_decode and
typescript.unknown_union_member (run by TestUnionKeysBehavior inside each
feed-unions package). UNION_KEYS_MODE names the package's mode: "default",
"tag", "pass" (unknown_union_member = "pass_through") or "tag-pass".

Feed is a union its kind discriminates. Its members decode on their own a
relative URL in a Network.Url field, an integer past 2^53 in a
Generic.Int64 field and a code its Identity.Slug pattern refuses. By
default no member of Feed reads them; under "tag" Feed reads them as the
member its kind names, and validateFeed refuses them with the member's
errors. A value no member reads throws by default and is returned as it is
under "pass_through", where validateFeed and the validating parsers refuse
it. Target has no discriminator and picks its member by the structural
predicate in every mode.
*/
import { describe, expect, test } from 'bun:test';
import {
  ParseError,
  parseCodeFeedFromJSON,
  parseCountFeedFromJSON,
  parseFeedFromJSON,
  parseFeedJson,
  parseLinkFeedFromJSON,
  parseSubscriptionFromJSON,
  parseSubscriptionJson,
  parseTargetFromJSON,
  validateFeed,
  validateSubscription,
} from './index';

const mode = process.env.UNION_KEYS_MODE ?? '';
const byTag = mode === 'tag' || mode === 'tag-pass';
const passThrough = mode === 'pass' || mode === 'tag-pass';

/** The reason every union refusal carries. */
const mismatch = 'does not match the declared type';

/** The error validateFeed gives a value no member reads under "pass_through". */
const noMember = { $: [{ validator: 'union', message: 'matches no member of Feed' }] };

/** Runs parse and returns the ParseError it throws, failing when it throws none. */
function refusal(parse: () => unknown): ParseError {
  try {
    parse();
  } catch (error) {
    expect(error).toBeInstanceOf(ParseError);
    return error as ParseError;
  }
  throw new Error('expected a ParseError');
}

/**
 * Payloads whose member decodes on its own, though a scalar's rules refuse
 * the value of field, each with the member's parser.
 */
const broken = [
  { payload: { kind: 'link', href: '/feeds/latest' }, field: 'href', member: parseLinkFeedFromJSON },
  { payload: { kind: 'count', start: 2 ** 60 }, field: 'start', member: parseCountFeedFromJSON },
  { payload: { kind: 'code', code: 'PA-RT-001' }, field: 'code', member: parseCodeFeedFromJSON },
];

/** Payloads whose member's rules accept them. */
const valid = [
  { kind: 'link', href: 'https://example.com/feeds/latest' },
  { kind: 'count', start: Number.MAX_SAFE_INTEGER },
  { kind: 'code', code: 'pa-rt-001' },
];

test('UNION_KEYS_MODE names a mode', () => {
  expect(['default', 'tag', 'pass', 'tag-pass']).toContain(mode);
});

describe('a member whose values break its scalars\' rules', () => {
  test('decodes on its own in every mode', () => {
    for (const { payload, member } of broken) {
      expect(member({ ...payload })).toEqual(payload as never);
    }
  });

  if (byTag) {
    test('reads through Feed as the member its kind names', () => {
      for (const { payload, member } of broken) {
        const parsed = parseFeedFromJSON(payload);
        expect(parsed).toEqual(member({ ...payload }));
        // The member's parser read it: a copy, not the value as it was given.
        expect(parsed).not.toBe(payload as never);
      }
    });

    test('validateFeed refuses it with the member\'s errors, and so do the validating parsers', () => {
      for (const { payload, field } of broken) {
        const errors = validateFeed(payload as never);
        expect(errors).not.toBe(true);
        expect(Object.keys(errors as object)).toEqual([field]);
        const refused = refusal(() => parseFeedJson(payload));
        expect(refused.reason).toBe('validation failed');
        expect(refused.errors).toEqual(errors as never);
      }
    });

    test('a type that holds Feed reads it the same way, and its validator refuses it at the field\'s path', () => {
      for (const { payload, field, member } of broken) {
        const subscription = parseSubscriptionFromJSON({ feed: payload, feeds: [payload], byName: { a: payload } });
        expect(subscription.feed).toEqual(member({ ...payload }) as never);
        expect(subscription.feeds?.[0]).toEqual(member({ ...payload }) as never);
        expect(subscription.byName?.a).toEqual(member({ ...payload }) as never);
        const errors = validateSubscription({ feed: payload, feeds: [payload] } as never) as Record<string, Record<string, unknown>>;
        expect(Object.keys(errors.feed)).toEqual([field]);
        expect(Object.keys(errors['feeds[0]'])).toEqual([field]);
        expect(refusal(() => parseSubscriptionJson({ feed: payload })).reason).toBe('validation failed');
      }
    });
  } else if (passThrough) {
    test('reads as no member, so parseFeedFromJSON returns it as it is and validateFeed refuses it', () => {
      for (const { payload } of broken) {
        expect(parseFeedFromJSON(payload)).toBe(payload as never);
        expect(validateFeed(payload as never)).toEqual(noMember);
      }
    });
  } else {
    test('reads as no member of Feed, which refuses it, and validateFeed leaves it to the parser', () => {
      for (const { payload } of broken) {
        const refused = refusal(() => parseFeedFromJSON(payload));
        expect(refused.reason).toBe(mismatch);
        expect(refused.message).toBe(
          `parseFeed: no member of Feed reads the payload, whose kind is "${payload.kind}" (one of "link", "mirror", "count", "code")`
        );
        expect(validateFeed(payload as never)).toBe(true);
        expect(refusal(() => parseSubscriptionFromJSON({ feed: payload })).reason).toBe(mismatch);
      }
    });
  }
});

describe('a member whose values its rules accept', () => {
  test('reads through Feed and validates in every mode', () => {
    for (const payload of valid) {
      expect(parseFeedFromJSON({ ...payload })).toEqual(payload as never);
      expect(validateFeed(payload as never)).toBe(true);
      expect(parseFeedJson(payload)).toEqual(payload);
    }
    // The member is the one the kind names: a link without its href is a
    // link that breaks its own rule, a count without a start a count.
    if (byTag) {
      expect(Object.keys(validateFeed({ kind: 'link' } as never) as object)).toEqual(['href']);
    }
    expect(validateFeed({ kind: 'count' } as never)).toBe(true);
  });
});

describe('a value no member of Feed reads', () => {
  // An unknown, absent or non-string kind; a value that is no object.
  const unread: unknown[] = [{ kind: 'poll', observedRevision: {} }, { href: '/x' }, { kind: 7 }, 'link', [{ kind: 'link' }]];

  if (passThrough) {
    test('parseFeedFromJSON returns it as it is', () => {
      for (const value of unread) {
        expect(parseFeedFromJSON(value)).toBe(value as never);
      }
    });

    test('a type that holds Feed keeps it as it is, in a field, a list and a map', () => {
      const poll = { kind: 'poll', observedRevision: {} };
      const subscription = parseSubscriptionFromJSON({ feed: poll, feeds: [valid[0], poll], byName: { a: poll } });
      expect(subscription.feed).toBe(poll as never);
      expect(subscription.feeds?.[0]).toEqual(valid[0] as never);
      expect(subscription.feeds?.[1]).toBe(poll as never);
      expect(subscription.byName?.a).toBe(poll as never);
    });

    test('validateFeed and the validating parsers refuse it', () => {
      for (const value of unread) {
        expect(validateFeed(value as never)).toEqual(noMember);
        expect(refusal(() => parseFeedJson(value)).reason).toBe('validation failed');
      }
      expect(validateFeed(null)).toBe(true);
      expect(validateFeed(undefined)).toBe(true);
      const poll = { kind: 'poll', observedRevision: {} };
      const errors = validateSubscription({ feed: poll, feeds: [valid[0], poll], byName: { a: poll } } as never);
      expect(errors).toEqual({ feed: noMember, 'feeds[1]': noMember, 'byName.a': noMember } as never);
      const refused = refusal(() => parseSubscriptionJson({ feed: poll }));
      expect(refused.reason).toBe('validation failed');
      expect(refused.errors).toEqual({ feed: noMember } as never);
    });
  } else {
    test('parseFeedFromJSON refuses it, naming the kind', () => {
      for (const value of unread) {
        expect(refusal(() => parseFeedFromJSON(value)).reason).toBe(mismatch);
        expect(validateFeed(value as never)).toBe(true);
      }
      const one = ' (one of "link", "mirror", "count", "code")';
      expect(refusal(() => parseFeedFromJSON({ kind: 'poll' })).message).toBe(
        'parseFeed: no member of Feed reads the payload, whose kind is "poll"' + one
      );
      expect(refusal(() => parseFeedFromJSON({ href: '/x' })).message).toBe(
        'parseFeed: no member of Feed reads the payload, whose kind is absent' + one
      );
      expect(refusal(() => parseFeedFromJSON({ kind: 7 })).message).toBe(
        'parseFeed: no member of Feed reads the payload, whose kind is 7' + one
      );
      expect(refusal(() => parseFeedFromJSON('link')).message).toBe('parseFeed expects an object input');
      expect(refusal(() => parseSubscriptionFromJSON({ feed: { kind: 'poll' } })).reason).toBe(mismatch);
    });
  }

  test('null and undefined are returned as they are', () => {
    expect(parseFeedFromJSON(null)).toBeNull();
    expect(parseFeedFromJSON(undefined)).toBeUndefined();
  });
});

describe('Target, which has no discriminator, picks by the structural predicate', () => {
  test('a member that reads the payload is picked', () => {
    expect(parseTargetFromJSON({ href: 'https://example.com/a' })).toEqual({ href: 'https://example.com/a' });
    expect(parseTargetFromJSON({ note: 'n' })).toEqual({ note: 'n' });
  });

  test('a relative URL is no member\'s, as the scalar\'s rules hold it', () => {
    const relative = { href: '/a' };
    if (passThrough) {
      expect(parseTargetFromJSON(relative)).toBe(relative as never);
    } else {
      const refused = refusal(() => parseTargetFromJSON(relative));
      expect(refused.reason).toBe(mismatch);
      expect(refused.message).toBe('parseTarget: no member of Target reads the payload');
    }
  });
});
