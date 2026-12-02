// Bootstrap placeholder for a drainer's wake relay (#862; wakes.go).
// Deployed once in infrastructure so waking drainers can bind WAKE_<WORKER>
// before the woken drainer's Workflow exists; replaced in rollout by
// wake-relay.js bound to WORKFLOW.

import { WorkerEntrypoint } from 'cloudflare:workers';

export default class WakeRelayBootstrap extends WorkerEntrypoint {
  async create() {}

  async fetch() {
    return new Response('bootstrapping', { status: 503 });
  }
}
