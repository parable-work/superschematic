import { useState } from 'react';
import type { TicketsListTicketsFilter, TicketsListTicketsSort } from '@desk/desk-api-sdk';
import { useListTicketsPages } from '@desk/desk-api-sdk/react';
import { TicketPriority } from '@desk/desk-api-types/types';
import { TicketPriorityOptions, TicketStatusStateOptions, ticketsOpenTicketOperation } from '@desk/desk-api-ui';
import { OperationForm } from '@desk/desk-api-ui/react';
import { Message, Muted } from '@/components/message.tsx';
import { Button } from '@/components/ui/button.tsx';
import { Dialog, DialogContent, DialogDescription, DialogTitle, DialogTrigger } from '@/components/ui/dialog.tsx';
import { Input, Select } from '@/components/ui/input.tsx';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table.tsx';
import { Link, navigate } from '@/lib/route.tsx';
import { useSdk } from '@/lib/sdk.ts';
import { cn } from '@/lib/utils.ts';

export function TicketsScreen() {
  const [q, setQ] = useState('');
  const [filter, setFilter] = useState<TicketsListTicketsFilter>({ status: { in: ['open', 'pending'] } });
  const [sort, setSort] = useState<TicketsListTicketsSort>('-updatedAt');

  // The live list: the server sends each page again when a ticket changes,
  // whoever changed it. Nothing here polls, and no write asks for a reload.
  const { state, loadMore, retry } = useListTicketsPages({ q: q || undefined, filter, sort, limit: 25 });

  return (
    <div className="flex flex-col gap-6">
      <div className="flex items-center justify-between">
        <h1>Tickets</h1>
        <OpenTicket />
      </div>
      <div className="flex flex-wrap gap-3">
        <Input className="w-64" type="search" aria-label="Search by subject" placeholder="Search by subject" value={q} onChange={event => setQ(event.target.value)} />
        <Select
          className="w-40"
          aria-label="Status"
          value={typeof filter.status === 'string' ? filter.status : filter.status ? 'unsolved' : ''}
          onChange={({ target: { value } }) => setFilter({ ...filter, status: value === 'unsolved' ? { in: ['open', 'pending'] } : value || undefined })}
        >
          <option value="unsolved">Unsolved</option>
          <option value="">Any status</option>
          {TicketStatusStateOptions.map(option => (
            <option key={option.value} value={option.value}>
              {option.label}
            </option>
          ))}
        </Select>
        <Select
          className="w-40"
          aria-label="Priority"
          value={typeof filter.priority === 'string' ? filter.priority : ''}
          onChange={event => setFilter({ ...filter, priority: (event.target.value || undefined) as TicketPriority | undefined })}
        >
          <option value="">Any priority</option>
          {TicketPriorityOptions.map(option => (
            <option key={option.value} value={option.value}>
              {option.label}
            </option>
          ))}
        </Select>
        <Select className="w-48" aria-label="Sort" value={String(sort)} onChange={event => setSort(event.target.value as TicketsListTicketsSort)}>
          <option value="-updatedAt">Last changed first</option>
          <option value="createdAt">Oldest first</option>
        </Select>
      </div>

      {state.status === 'loading' ? <Muted>Loading</Muted> : null}
      {state.status === 'error' ? (
        <div className="flex items-center gap-3">
          <Message error={state.error} />
          <Button variant="outline" size="sm" onClick={retry}>
            Try again
          </Button>
        </div>
      ) : null}
      {state.status === 'success' && state.data.length === 0 ? <Muted>No ticket matches.</Muted> : null}
      {state.status === 'success' && state.data.length > 0 ? (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Subject</TableHead>
              <TableHead>Customer</TableHead>
              <TableHead>Status</TableHead>
              <TableHead>Priority</TableHead>
              <TableHead>Assignee</TableHead>
              <TableHead>Changed</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {state.data.map(ticket => (
              <TableRow key={ticket.id}>
                <TableCell>
                  <Link href={`/tickets/${ticket.id}`}>{ticket.subject}</Link>
                  {ticket.audience === 'private' ? <span className="text-muted-foreground"> (only you)</span> : null}
                </TableCell>
                <TableCell>{ticket.customer.name}</TableCell>
                <TableCell>{ticket.status}</TableCell>
                <TableCell className={cn(ticket.priority === TicketPriority.Urgent && 'text-destructive font-medium')}>{ticket.priority}</TableCell>
                <TableCell>{ticket.assignee?.name ?? 'Nobody'}</TableCell>
                <TableCell>{ticket.updatedAt.toLocaleString()}</TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      ) : null}
      {state.status === 'success' && state.hasMore ? (
        <Button variant="outline" className="self-start" disabled={state.loadingMore} onClick={loadMore}>
          More tickets
        </Button>
      ) : null}
    </div>
  );
}

function OpenTicket() {
  const sdk = useSdk();
  return (
    <Dialog>
      <DialogTrigger asChild>
        <Button>Open a ticket</Button>
      </DialogTrigger>
      <DialogContent>
        <DialogTitle>Open a ticket</DialogTitle>
        <DialogDescription>Everyone at the desk sees it, unless it is for you only.</DialogDescription>
        {/* The generated form: its fields, their checks, and the selects of customers and people come from OpenTicketInput. */}
        <div className="generated">
          <OperationForm op={ticketsOpenTicketOperation} client={sdk} onDone={ticket => navigate(`/tickets/${ticket.id}`)} />
        </div>
      </DialogContent>
    </Dialog>
  );
}
