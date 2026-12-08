// Native workerd R2 + Workflows fixture (#1084): exercises openR2Bucket over
// workerd's built-in `r2_buckets` binding and WorkflowEntrypoint (`JobRun`)
// over workerd's built-in `workflows` binding via wrangler.jsonc.
import { WorkflowEntrypoint, type WorkflowEvent, type WorkflowStep } from 'cloudflare:workers';
import { NonRetryableError } from 'cloudflare:workflows';
import { openR2Bucket } from '../../../../dist/r2.js';
import { binding, type WorkersEnv } from '../../../../dist/workers.js';

interface JobPayload {
  readonly bundle?: string;
}

interface WorkflowInstanceHandle {
  readonly id: string;
  status(): Promise<{ status: string; output?: unknown; error?: unknown }>;
}

interface WorkflowBinding {
  create(options: { id: string; params?: JobPayload }): Promise<WorkflowInstanceHandle>;
}

export class JobRun extends WorkflowEntrypoint {
  async run(event: WorkflowEvent<JobPayload>, step: WorkflowStep): Promise<{ ran: string }> {
    const bundle = await step.do('check bundle', async () => {
      if (!event.payload?.bundle || event.payload.bundle !== 'sha256:expected') {
        throw new NonRetryableError('bundle mismatch');
      }
      return event.payload.bundle;
    });
    return await step.do('execute job', async () => ({ ran: bundle }));
  }
}

function check(cond: unknown, msg: string): asserts cond {
  if (!cond) throw new Error(msg);
}

async function waitForStatus(instance: WorkflowInstanceHandle, terminal: readonly string[]): Promise<{ status: string; output?: unknown; error?: unknown }> {
  const deadline = Date.now() + 10_000;
  while (Date.now() < deadline) {
    const current = await instance.status();
    if (terminal.includes(current.status)) return current;
    await new Promise(resolve => setTimeout(resolve, 25));
  }
  throw new Error(`workflow ${instance.id} did not reach ${terminal.join('/')} in time`);
}

export default {
  async test(_controller: unknown, env: WorkersEnv): Promise<void> {
    // 1. Native R2 bucket via openR2Bucket.
    const r2 = binding(env, 'MEDIA', 'r2');
    const bucket = openR2Bucket(r2, {
      name: 'test-media',
      binding: 'MEDIA',
      r2: {
        account: '0123456789abcdef0123456789abcdef',
        accessKeyId: 'test-access-key',
        token: 'test-secret-token',
      },
    });
    await bucket.put('docs/hello.txt', new TextEncoder().encode('hello workerd r2'), { contentType: 'text/plain' });
    const head = await bucket.head('docs/hello.txt');
    check(head !== null && head.size === 16 && head.contentType === 'text/plain', `unexpected head: ${JSON.stringify(head)}`);
    const got = await bucket.get('docs/hello.txt');
    check(got !== null, 'expected object from R2');
    const text = await new Response(got.body).text();
    check(text === 'hello workerd r2', `unexpected R2 body: ${JSON.stringify(text)}`);
    const listed = await bucket.list({ prefix: 'docs/' });
    check(listed.objects.length === 1 && listed.objects[0]!.name === 'docs/hello.txt', `unexpected list: ${JSON.stringify(listed)}`);
    const signed = await bucket.signedUrl('docs/hello.txt', { method: 'GET', expiresInSeconds: 60 });
    check(signed.includes('r2.cloudflarestorage.com') && signed.includes('X-Amz-Signature='), `unexpected signedUrl: ${signed}`);
    await bucket.delete('docs/hello.txt');
    check((await bucket.head('docs/hello.txt')) === undefined, 'expected deleted object to be absent');

    // 2. Native WorkflowEntrypoint execution (success + NonRetryableError).
    const wf = env.JOB_RUN as WorkflowBinding;
    const ok = await wf.create({ id: 'run-ok-1', params: { bundle: 'sha256:expected' } });
    const okStatus = await waitForStatus(ok, ['complete', 'errored']);
    check(okStatus.status === 'complete', `expected workflow complete, got ${JSON.stringify(okStatus)}`);
    check((okStatus.output as { ran?: string })?.ran === 'sha256:expected', `unexpected workflow output: ${JSON.stringify(okStatus)}`);

    const bad = await wf.create({ id: 'run-bad-1', params: { bundle: 'sha256:wrong' } });
    const badStatus = await waitForStatus(bad, ['complete', 'errored']);
    check(badStatus.status === 'errored', `expected workflow errored on NonRetryableError, got ${JSON.stringify(badStatus)}`);
  },
};
