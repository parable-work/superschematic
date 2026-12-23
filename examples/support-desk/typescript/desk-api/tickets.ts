import { behaviorCaller, behaviorOperation } from '@superschematic/http-runtime';
import type { Deps, TicketsImplementation } from '@desk/desk-api-api';

export function tickets(deps: Deps): TicketsImplementation {
  return {
    // Written by hand because it is two writes that stand or fall together:
    // the last reply, and the Workflow's move to solved.
    //
    // withBehaviorCaller says who moves the ticket, which the Workflow needs:
    // it checks the permission a transition names against this caller. A
    // generated operation does the same for itself. behaviorOperation answers
    // a refused move as the generated route does, with 409 or 403.
    solveTicket: ({ id, input }, ctx) =>
      behaviorOperation(() =>
        deps.orm.withBehaviorCaller(behaviorCaller(ctx)).transaction(async tx => {
          // The move goes first: it answers 404 for a ticket the caller may not see.
          await tx.ticket.status.transition(id, { to: 'solved' });
          await tx.ticketComment.createOne({ ticketId: id, body: input.reply });
          return tx.ticket.getOne(id, { include: { customer: true, assignee: true } });
        })
      ),
  };
}
