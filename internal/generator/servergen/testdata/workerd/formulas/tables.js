// d1.capnp's Worker that gives the D1 database the build's tables: its
// create.sql as one query, since a trigger's body holds semicolons and
// workerd's D1 runs every statement of a query.
import schema from './create.sql';

export default {
  async test(_controller, env) {
    await env.DB.prepare(schema).run();
  },
};
