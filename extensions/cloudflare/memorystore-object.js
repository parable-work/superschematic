// The Worker + SQLite Durable Object module backing `cloudflare.memorystore`
// (D75, #652). Embedded into the cloudflare extension so every memory store
// deployable runs this module without a separate JS build step.
//
// Each Durable Object shard hosts one key or pub/sub channel and exposes:
//   - POST /increment { key, ttlMs }         -> { value }
//   - POST /count     { key }                -> { value }
//   - POST /claim     { key, ttlMs }         -> { claimed }
//   - POST /delete    { key }                -> 204 No Content
//   - POST /publish   { channel, dataBase64 }-> { delivered }
//   - GET  /subscribe?channel=<name>         -> text/event-stream
//   - alarm()                                -> expires stale rows and reschedules

import { DurableObject } from 'cloudflare:workers';

const MAX_MESSAGE_BYTES = 64 * 1024;
const MAX_TTL_MS = 7 * 24 * 60 * 60 * 1000;
const textEncoder = new TextEncoder();

function base64ToBytes(encoded) {
  const binary = atob(encoded);
  const out = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) {
    out[i] = binary.charCodeAt(i);
  }
  return out;
}

function jsonBody(data, status = 200) {
  return new Response(JSON.stringify(data), {
    status,
    headers: { 'content-type': 'application/json' },
  });
}

export class MemoryStoreObject extends DurableObject {
  constructor(ctx, env) {
    super(ctx, env);
    this.subscribers = new Map();
    this.schemaReady = false;
    this.initPromise = this.ctx.blockConcurrencyWhile(async () => {
      this.ensureSchema();
    });
  }

  ensureSchema() {
    if (this.schemaReady) return;
    this.ctx.storage.sql.exec(
      `CREATE TABLE IF NOT EXISTS ms_counters (
        key TEXT PRIMARY KEY,
        value INTEGER NOT NULL,
        expires_at INTEGER NOT NULL
      )`
    );
    this.ctx.storage.sql.exec(
      `CREATE TABLE IF NOT EXISTS ms_claims (
        key TEXT PRIMARY KEY,
        expires_at INTEGER NOT NULL
      )`
    );
    this.schemaReady = true;
  }

  async scheduleAlarmFor(expiresAt, now) {
    const current = await this.ctx.storage.getAlarm();
    if (current === null || current <= now || expiresAt < current) {
      await this.ctx.storage.setAlarm(expiresAt);
    }
  }

  async rescheduleNextAlarm() {
    const cRows = this.ctx.storage.sql.exec('SELECT MIN(expires_at) AS next_exp FROM ms_counters').toArray();
    const kRows = this.ctx.storage.sql.exec('SELECT MIN(expires_at) AS next_exp FROM ms_claims').toArray();
    const candidates = [cRows[0]?.next_exp, kRows[0]?.next_exp].filter((v) => typeof v === 'number' && Number.isFinite(v));
    if (candidates.length > 0) {
      await this.ctx.storage.setAlarm(Math.min(...candidates));
    }
  }

  async alarm() {
    await this.initPromise;
    const now = Date.now();
    this.ctx.storage.sql.exec('DELETE FROM ms_counters WHERE expires_at <= ?', now);
    this.ctx.storage.sql.exec('DELETE FROM ms_claims WHERE expires_at <= ?', now);
    await this.rescheduleNextAlarm();
  }

  async fetch(request) {
    await this.initPromise;
    const url = new URL(request.url);
    const method = request.method.toUpperCase();

    if (method === 'GET' && url.pathname === '/subscribe') {
      const channel = url.searchParams.get('channel') ?? '';
      if (!channel) return jsonBody({ error: 'missing channel' }, 400);
      let controllerRef;
      const stream = new ReadableStream({
        start: (controller) => {
          controllerRef = controller;
          let set = this.subscribers.get(channel);
          if (!set) {
            set = new Set();
            this.subscribers.set(channel, set);
          }
          set.add(controller);
          controller.enqueue(textEncoder.encode(': ok\n\n'));
        },
        cancel: () => {
          if (controllerRef) {
            const set = this.subscribers.get(channel);
            set?.delete(controllerRef);
            if (set && set.size === 0) this.subscribers.delete(channel);
          }
        },
      });
      return new Response(stream, {
        status: 200,
        headers: {
          'content-type': 'text/event-stream',
          'cache-control': 'no-cache, no-transform',
        },
      });
    }

    if (method !== 'POST') {
      return jsonBody({ error: 'method not allowed' }, 405);
    }

    let body;
    try {
      body = await request.json();
    } catch {
      return jsonBody({ error: 'invalid json' }, 400);
    }

    if (url.pathname === '/increment') {
      const key = typeof body?.key === 'string' ? body.key : '';
      const ttlMs = typeof body?.ttlMs === 'number' ? body.ttlMs : NaN;
      if (!key || !Number.isInteger(ttlMs) || ttlMs < 1 || ttlMs > MAX_TTL_MS) {
        return jsonBody({ error: 'invalid key or ttlMs' }, 400);
      }
      const now = Date.now();
      const rows = this.ctx.storage.sql
        .exec('SELECT value, expires_at FROM ms_counters WHERE key = ?', key)
        .toArray();
      const existing = rows[0];
      if (!existing || existing.expires_at <= now) {
        const expiresAt = now + ttlMs;
        this.ctx.storage.sql.exec(
          'INSERT INTO ms_counters (key, value, expires_at) VALUES (?, ?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value, expires_at = excluded.expires_at',
          key,
          1,
          expiresAt
        );
        await this.scheduleAlarmFor(expiresAt, now);
        return jsonBody({ value: 1 });
      }
      const next = existing.value + 1;
      this.ctx.storage.sql.exec('UPDATE ms_counters SET value = ? WHERE key = ?', next, key);
      return jsonBody({ value: next });
    }

    if (url.pathname === '/count') {
      const key = typeof body?.key === 'string' ? body.key : '';
      if (!key) return jsonBody({ error: 'missing key' }, 400);
      const now = Date.now();
      const rows = this.ctx.storage.sql
        .exec('SELECT value, expires_at FROM ms_counters WHERE key = ?', key)
        .toArray();
      const existing = rows[0];
      if (!existing || existing.expires_at <= now) {
        if (existing) this.ctx.storage.sql.exec('DELETE FROM ms_counters WHERE key = ?', key);
        return jsonBody({ value: 0 });
      }
      return jsonBody({ value: existing.value });
    }

    if (url.pathname === '/claim') {
      const key = typeof body?.key === 'string' ? body.key : '';
      const ttlMs = typeof body?.ttlMs === 'number' ? body.ttlMs : NaN;
      if (!key || !Number.isInteger(ttlMs) || ttlMs < 1 || ttlMs > MAX_TTL_MS) {
        return jsonBody({ error: 'invalid key or ttlMs' }, 400);
      }
      const now = Date.now();
      const rows = this.ctx.storage.sql
        .exec('SELECT expires_at FROM ms_claims WHERE key = ?', key)
        .toArray();
      const existing = rows[0];
      if (existing && existing.expires_at > now) {
        return jsonBody({ claimed: false });
      }
      const expiresAt = now + ttlMs;
      this.ctx.storage.sql.exec(
        'INSERT INTO ms_claims (key, expires_at) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET expires_at = excluded.expires_at',
        key,
        expiresAt
      );
      await this.scheduleAlarmFor(expiresAt, now);
      return jsonBody({ claimed: true });
    }

    if (url.pathname === '/delete') {
      const key = typeof body?.key === 'string' ? body.key : '';
      if (!key) return jsonBody({ error: 'missing key' }, 400);
      this.ctx.storage.sql.exec('DELETE FROM ms_counters WHERE key = ?', key);
      this.ctx.storage.sql.exec('DELETE FROM ms_claims WHERE key = ?', key);
      return new Response(null, { status: 204 });
    }

    if (url.pathname === '/publish') {
      const channel = typeof body?.channel === 'string' ? body.channel : '';
      const dataBase64 = typeof body?.dataBase64 === 'string' ? body.dataBase64 : '';
      if (!channel) return jsonBody({ error: 'missing channel' }, 400);
      let decoded;
      try {
        decoded = base64ToBytes(dataBase64);
      } catch {
        return jsonBody({ error: 'invalid dataBase64' }, 400);
      }
      if (decoded.byteLength > MAX_MESSAGE_BYTES) {
        return jsonBody({ error: 'message too large' }, 413);
      }
      const set = this.subscribers.get(channel);
      let delivered = 0;
      if (set && set.size > 0) {
        const frame = textEncoder.encode(`data: ${dataBase64}\n\n`);
        for (const controller of [...set]) {
          try {
            controller.enqueue(frame);
            delivered++;
          } catch {
            set.delete(controller);
          }
        }
        if (set.size === 0) this.subscribers.delete(channel);
      }
      return jsonBody({ delivered });
    }

    return jsonBody({ error: 'not found' }, 404);
  }
}

export default {
  fetch() {
    return new Response('not found\n', { status: 404 });
  },
};
