import { useCallback, useState, type FormEvent } from 'react';
import { ApiError } from '@desk/desk-api-sdk';
import { useAddComment, useSolveTicket, useStatusTransition, useUpdateTicket } from '@desk/desk-api-sdk/react';
import type { AgentView, TicketCommentView, TicketPriority, TicketStatusState, TicketView, UpdateTicketInput } from '@desk/desk-api-types/types';
import { TicketPriorityOptions, TicketStatusStateOptions } from '@desk/desk-api-ui';
import { Message, Muted } from '@/components/message.tsx';
import { Button } from '@/components/ui/button.tsx';
import { Input, Select, Textarea } from '@/components/ui/input.tsx';
import { collect, useLoad, useSdk, type Loaded } from '@/lib/sdk.ts';

export function TicketScreen({ id }: { id: string }) {
  const sdk = useSdk();
  const ticket = useLoad(useCallback(signal => sdk.tickets.getTicket(id, signal), [sdk, id]));
  const agents = useLoad(useCallback(signal => collect(sdk.agents.listAgentsAll(undefined, signal)), [sdk]));
  const comments = useLoad(useCallback(signal => collect(sdk.comments.listCommentsAll(id, undefined, signal)), [sdk, id]));

  if (!ticket.data) return ticket.error ? <Message error={ticket.error} /> : <Muted>Loading</Muted>;
  return (
    <div className="grid gap-10 md:grid-cols-[3fr_2fr]">
      <TicketForm ticket={ticket.data} agents={agents.data ?? []} />
      <div className="flex flex-col gap-8">
        <Status
          ticket={ticket.data}
          onMoved={() => {
            ticket.reload();
            comments.reload();
          }}
        />
        <Comments ticketId={id} comments={comments} />
      </div>
    </div>
  );
}

type Draft = Required<UpdateTicketInput>;
type Field = keyof Draft;

const LABELS: Record<Field, string> = { subject: 'Subject', body: 'Request', priority: 'Priority', assigneeId: 'Assignee' };
const FIELDS = Object.keys(LABELS) as Field[];

function draftOf(ticket: TicketView): Draft {
  return { subject: ticket.subject, body: ticket.body, priority: ticket.priority, assigneeId: ticket.assigneeId ?? null };
}

/** What the person changed: the members of draft that differ from the row it began as. */
function changesOf(from: TicketView, draft: Draft): UpdateTicketInput {
  const was = draftOf(from);
  return Object.fromEntries(FIELDS.filter(field => draft[field] !== was[field]).map(field => [field, draft[field]]));
}

/**
 * The ticket's form, which never writes over someone else's edit.
 *
 * base is the row the person began from. A save sends its _version as
 * If-Match, and only the fields they changed. When another write came first
 * the server answers 409 and writes nothing; the form then reads the row
 * again, shows what differs, and lets the person choose. Their text is
 * never lost.
 */
function TicketForm({ ticket, agents }: { ticket: TicketView; agents: AgentView[] }) {
  const sdk = useSdk();
  const update = useUpdateTicket();
  const [base, setBase] = useState(ticket);
  const [draft, setDraft] = useState(() => draftOf(ticket));
  const [newer, setNewer] = useState<TicketView>();
  const [error, setError] = useState<Error>();

  const changes = changesOf(base, draft);
  const changed = Object.keys(changes) as Field[];

  // The row the page reads again after a move carries a new _version. With
  // nothing typed, begin from it; with something typed, the next save asks.
  if (ticket._version > base._version && changed.length === 0) {
    setBase(ticket);
    setDraft(draftOf(ticket));
  }

  async function save(event: FormEvent) {
    event.preventDefault();
    setError(undefined);
    const sent = await update.send(base.id, changes, { ifMatch: base._version });
    if (sent.status === 'success') {
      setBase(sent.data);
      setDraft(draftOf(sent.data));
    } else if (sent.error instanceof ApiError && sent.error.statusCode === 409) {
      // The read fails too when the other write deleted the ticket.
      await sdk.tickets.getTicket(base.id).then(setNewer, setError);
    } else {
      setError(sent.error);
    }
  }

  function settle(row: TicketView, keep: UpdateTicketInput) {
    setBase(row);
    setDraft({ ...draftOf(row), ...keep });
    setNewer(undefined);
  }

  const show = (field: Field, value: string | null | undefined) => (field === 'assigneeId' ? (agents.find(agent => agent.id === value)?.name ?? 'Nobody') : value);

  return (
    <form className="flex flex-col gap-4" onSubmit={save}>
      <h1>{base.customer.name}</h1>
      <label className="flex flex-col gap-1.5 font-medium">
        {LABELS.subject}
        <Input value={draft.subject ?? ''} onChange={event => setDraft({ ...draft, subject: event.target.value })} />
      </label>
      <label className="flex flex-col gap-1.5 font-medium">
        {LABELS.body}
        <Textarea className="min-h-48" value={draft.body ?? ''} onChange={event => setDraft({ ...draft, body: event.target.value })} />
      </label>
      <div className="grid grid-cols-2 gap-4">
        <label className="flex flex-col gap-1.5 font-medium">
          {LABELS.priority}
          <Select value={draft.priority ?? ''} onChange={event => setDraft({ ...draft, priority: event.target.value as TicketPriority })}>
            {TicketPriorityOptions.map(option => (
              <option key={option.value} value={option.value}>
                {option.label}
              </option>
            ))}
          </Select>
        </label>
        <label className="flex flex-col gap-1.5 font-medium">
          {LABELS.assigneeId}
          <Select value={draft.assigneeId ?? ''} onChange={event => setDraft({ ...draft, assigneeId: agents.find(agent => agent.id === event.target.value)?.id ?? null })}>
            <option value="">Nobody</option>
            {agents.map(agent => (
              <option key={agent.id} value={agent.id}>
                {agent.name}
              </option>
            ))}
          </Select>
        </label>
      </div>

      {newer ? (
        <section role="alert" aria-label="Someone else changed this ticket" className="bg-muted flex flex-col gap-3 rounded-md border p-4">
          <p className="font-medium">Someone else changed this ticket while you were editing. Nothing of yours is saved yet.</p>
          <dl className="grid grid-cols-[auto_1fr_1fr] gap-x-4 gap-y-1">
            <dt />
            <dd className="text-muted-foreground">Now</dd>
            <dd className="text-muted-foreground">Yours</dd>
            {FIELDS.filter(field => draftOf(newer)[field] !== draft[field]).map(field => (
              <div key={field} className="contents">
                <dt>{LABELS[field]}</dt>
                <dd>{show(field, draftOf(newer)[field])}</dd>
                <dd>{field in changes ? show(field, draft[field]) : 'Not changed'}</dd>
              </div>
            ))}
          </dl>
          <div className="flex gap-2">
            <Button size="sm" onClick={() => settle(newer, changes)}>
              Put my changes on the new version
            </Button>
            <Button size="sm" variant="outline" onClick={() => settle(newer, {})}>
              Drop my changes
            </Button>
          </div>
        </section>
      ) : null}

      {error ? <Message error={error} /> : null}
      <Button type="submit" className="self-start" disabled={changed.length === 0 || newer !== undefined || update.state.status === 'pending'}>
        Save
      </Button>
    </form>
  );
}

/** Where the ticket is, and its moves: the Workflow says which are allowed, and the server's refusal says why one is not. */
function Status({ ticket, onMoved }: { ticket: TicketView; onMoved: () => void }) {
  const transition = useStatusTransition();
  const solve = useSolveTicket();
  const [reply, setReply] = useState('');
  const unsolved = ticket.status === 'open' || ticket.status === 'pending';

  async function move(to: TicketStatusState) {
    if ((await transition.send(ticket.id, { to })).status === 'success') onMoved();
  }
  async function solveIt(event: FormEvent) {
    event.preventDefault();
    transition.reset();
    if ((await solve.send(ticket.id, { reply })).status !== 'success') return;
    setReply('');
    onMoved();
  }

  return (
    <section className="flex flex-col gap-3">
      <label className="flex items-center gap-3 font-medium">
        Status
        <Select className="w-40" value={ticket.status} onChange={event => void move(event.target.value as TicketStatusState)}>
          {TicketStatusStateOptions.map(option => (
            <option key={option.value} value={option.value}>
              {option.label}
            </option>
          ))}
        </Select>
      </label>
      {transition.state.status === 'error' ? <Message error={transition.state.error} /> : null}
      {unsolved ? (
        <form className="flex flex-col gap-2" onSubmit={solveIt}>
          <Textarea aria-label="Last reply" placeholder="Last reply" value={reply} onChange={event => setReply(event.target.value)} />
          <Button type="submit" variant="outline" className="self-start" disabled={!reply || solve.state.status === 'pending'}>
            Reply and solve
          </Button>
          {solve.state.status === 'error' ? <Message error={solve.state.error} /> : null}
        </form>
      ) : null}
    </section>
  );
}

function Comments({ ticketId, comments }: { ticketId: string; comments: Loaded<TicketCommentView[]> }) {
  const add = useAddComment();
  const [body, setBody] = useState('');

  async function send(event: FormEvent) {
    event.preventDefault();
    if ((await add.send(ticketId, { body })).status !== 'success') return;
    setBody('');
    comments.reload();
  }

  return (
    <section className="flex flex-col gap-3">
      <h2 className="font-medium">Comments</h2>
      {comments.error ? <Message error={comments.error} /> : null}
      {comments.data?.length === 0 ? <Muted>None yet.</Muted> : null}
      {comments.data?.map(comment => (
        <article key={comment.id} className="border-b pb-3">
          <Muted>{comment.createdAt.toLocaleString()}</Muted>
          <p className="whitespace-pre-wrap">{comment.body}</p>
        </article>
      ))}
      <form className="flex flex-col gap-2" onSubmit={send}>
        <Textarea aria-label="Comment" placeholder="Add a comment" value={body} onChange={event => setBody(event.target.value)} />
        <Button type="submit" variant="outline" className="self-start" disabled={!body || add.state.status === 'pending'}>
          Comment
        </Button>
        {add.state.status === 'error' ? <Message error={add.state.error} /> : null}
      </form>
    </section>
  );
}
