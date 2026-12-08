// Type-level checks of @superschematic/memory-store (D75). Nothing imports
// this file: `bun run typecheck`, which `make ts` runs, checks it, and fails
// on an @ts-expect-error that no longer errors.
import { channel, key } from "../src/index";

abstract class StockLevel {
  productId: string;
  onHand: number;
}

@channel()
export abstract class StockChanged {
  productId: string;
}

@channel({ payload: StockLevel, name: "stock.samples" })
export abstract class StockSamples {
  productId: string;
}

@key({ use: "claim", ttlSeconds: 600 })
export abstract class ReceiptSent {
  orderId: string;
}

@key({ use: "counter", maxTtlSeconds: 86400, name: "views" })
export abstract class ProductViews {
  productId: string;
  day: string;
}

@key({ use: "set", ttlSeconds: 45, maxMembers: 200 })
export abstract class PageViewers {
  pageId: string;
}

@key({ use: "set", ttlSeconds: 45, maxMembers: 200, name: "viewers" })
export abstract class NamedViewers {
  pageId: string;
}

// @ts-expect-error a channel keeps no message, so it takes no TTL
@channel({ ttlSeconds: 60 })
export abstract class TimedChannel {
  id: string;
}

// @ts-expect-error every key expires: it sets ttlSeconds or maxTtlSeconds
@key({ use: "counter" })
export abstract class Forever {
  id: string;
}

// @ts-expect-error a key sets one of ttlSeconds and maxTtlSeconds, not both
@key({ use: "claim", ttlSeconds: 60, maxTtlSeconds: 120 })
export abstract class Both {
  id: string;
}

// @ts-expect-error a key's use is counter, claim or set
@key({ use: "cache", ttlSeconds: 60 })
export abstract class Cached {
  id: string;
}

// @ts-expect-error a key holds a count, a claim or a set's members, never a value
@key({ use: "counter", ttlSeconds: 60, payload: StockLevel })
export abstract class Valued {
  id: string;
}

// @ts-expect-error a set states the most members it holds
@key({ use: "set", ttlSeconds: 45 })
export abstract class Unbounded {
  pageId: string;
}

// @ts-expect-error a set's members each live its ttlSeconds
@key({ use: "set", maxMembers: 200 })
export abstract class Timeless {
  pageId: string;
}

// @ts-expect-error a set takes no maxTtlSeconds: no call gives a member a TTL
@key({ use: "set", maxTtlSeconds: 45, maxMembers: 200 })
export abstract class PerCall {
  pageId: string;
}

// @ts-expect-error a set holds members, never a value
@key({ use: "set", ttlSeconds: 45, maxMembers: 200, payload: StockLevel })
export abstract class ValuedSet {
  pageId: string;
}

// @ts-expect-error only a set holds members
@key({ use: "counter", ttlSeconds: 60, maxMembers: 200 })
export abstract class CountedMembers {
  id: string;
}

// @ts-expect-error only a set holds members
@key({ use: "claim", maxTtlSeconds: 60, maxMembers: 200 })
export abstract class ClaimedMembers {
  id: string;
}

// @ts-expect-error a channel holds no members
@channel({ maxMembers: 200 })
export abstract class ChannelMembers {
  id: string;
}

// @ts-expect-error a payload is a class, not a string
@channel({ payload: "StockLevel" })
export abstract class Named {
  id: string;
}
