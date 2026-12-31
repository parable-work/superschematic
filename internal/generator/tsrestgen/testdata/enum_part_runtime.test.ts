/*
Sends $PART_REQUESTS to the generated router of fixture-enum-part-api and
writes what it answers to $PART_ANSWERS (run by
TestGeneratedRouterHoldsValuesToAPartOfAnEnum with API_DIR set to the
materialized package).
*/
import { expect, test } from 'bun:test';
import { Hono } from 'hono';
import { errorHandler, notFoundHandler } from '@superschematic/http-runtime/hono';

const { API_DIR, PART_REQUESTS, PART_ANSWERS } = process.env;
if (!API_DIR || !PART_REQUESTS || !PART_ANSWERS) throw new Error('API_DIR, PART_REQUESTS and PART_ANSWERS are required');
const { buildRouter } = await import(`${API_DIR}/router.ts`);

const view = async (args: { channel?: string; input?: { channel: string } }) => ({ channel: args.channel ?? args.input?.channel, again: null });

test('answers every request', async () => {
  const answers: unknown[] = [];
  for (const request of await Bun.file(PART_REQUESTS).json()) {
    const root = new Hono();
    root.route('/', buildRouter({ notices: { addNotice: view, tell: view, byChannel: view, last: view } }));
    root.notFound(notFoundHandler());
    root.onError(errorHandler());
    const response = await root.request(request.path, {
      method: request.method,
      ...(request.body ? { headers: { 'content-type': 'application/json' }, body: JSON.stringify(request.body) } : {}),
    });
    answers.push({ name: request.name, status: response.status, body: await response.json() });
  }
  await Bun.write(PART_ANSWERS, JSON.stringify(answers));
  expect(answers.length).toBeGreaterThan(0);
});
