// Holds the Secret<T> values of the one server a host runs, each a string
// binding workerd takes from the process's environment, which the wrapper
// script loads from the host's mode-0600 env file. The server binds each as
// a service of this Worker, so it reads one with get(), as it reads a
// Secrets Store secret on Cloudflare. Unlike workerd's own secrets-store.js,
// it needs no --experimental.
import { WorkerEntrypoint } from 'cloudflare:workers';

export class Secret extends WorkerEntrypoint {
  get() {
    const { name } = this.ctx.props;
    const value = this.env[name];
    // workerd binds a variable the environment does not have as null.
    if (typeof value !== 'string') throw new Error(`the environment has no ${name}`);
    return value;
  }
}
