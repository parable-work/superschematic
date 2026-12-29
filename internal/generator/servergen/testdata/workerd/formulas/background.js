// The tester of background.capnp: it gives the D1 database its tables,
// fires the job, the worker and the behavior worker through their service
// bindings, as a Cron Trigger fires each, and reads the badge each one's
// evaluator computed, which is the ticket's title in capitals.
import schema from './create.sql';

const fire = (worker, cron) => worker.scheduled({ cron, scheduledTime: Date.now() });

export default {
  async test(_controller, env) {
    await env.DB.prepare(schema).run();
    const holds = async (title, want) => {
      const row = await env.DB.prepare('SELECT badge, status FROM ticket WHERE title = ?1').bind(title).first();
      if (row?.badge !== want.badge || row?.status !== want.status) throw new Error(`${title} holds ${JSON.stringify(row)}, want ${JSON.stringify(want)}`);
    };

    // The job writes a ticket.
    await fire(env.RECOUNT, '0 * * * *');
    await holds('from the job', { badge: 'FROM THE JOB', status: 'open' });

    // The worker writes one per message, over two firings of one isolate.
    for (const title of ['from the queue', 'from the queue again']) {
      await env.DB.prepare('INSERT INTO intake_queue (title) VALUES (?1)').bind(title).run();
      await fire(env.TAKE_IN, '* * * * *');
      await holds(title, { badge: title.toUpperCase(), status: 'open' });
    }

    // A ticket no repository wrote holds no badge until the behavior worker
    // escalates it: its first firing arms the deadline the create starts,
    // and the next, once it is due, writes the row.
    await env.DB.prepare("INSERT INTO ticket (title, status, status_entered_at) VALUES ('from sql', 'open', ?1)").bind(new Date().toISOString()).run();
    await holds('from sql', { badge: null, status: 'open' });
    await fire(env.TICKET_TIMERS, '* * * * *');
    await scheduler.wait(1600);
    await fire(env.TICKET_TIMERS, '* * * * *');
    await holds('from sql', { badge: 'FROM SQL', status: 'escalated' });

    console.log('the job, the worker and the behavior worker settled their tickets under workerd');
  },
};
