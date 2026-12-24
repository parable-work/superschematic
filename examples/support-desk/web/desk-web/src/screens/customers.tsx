import { useCallback, useState } from 'react';
import type { CustomersListCustomersSort } from '@desk/desk-api-sdk';
import { customersCreateCustomerOperation } from '@desk/desk-api-ui';
import { OperationForm } from '@desk/desk-api-ui/react';
import { Message, Muted } from '@/components/message.tsx';
import { Button } from '@/components/ui/button.tsx';
import { Dialog, DialogContent, DialogDescription, DialogTitle, DialogTrigger } from '@/components/ui/dialog.tsx';
import { Input, Select } from '@/components/ui/input.tsx';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table.tsx';
import { useLoad, useSdk } from '@/lib/sdk.ts';

/** The customers, a page at a time: a Page<CustomerView> holds its items and next, the cursor of the page after. */
export function CustomersScreen() {
  const sdk = useSdk();
  const [q, setQ] = useState('');
  const [sort, setSort] = useState<CustomersListCustomersSort>('name');
  // The cursors of the pages read so far, so that Back has somewhere to go.
  const [cursors, setCursors] = useState<string[]>([]);
  const cursor = cursors.at(-1);
  const page = useLoad(useCallback(signal => sdk.customers.listCustomers({ q: q || undefined, sort, cursor, limit: 25 }, signal), [sdk, q, sort, cursor]));
  const [adding, setAdding] = useState(false);

  return (
    <div className="flex flex-col gap-6">
      <div className="flex items-center justify-between">
        <h1>Customers</h1>
        <Dialog open={adding} onOpenChange={setAdding}>
          <DialogTrigger asChild>
            <Button>Add a customer</Button>
          </DialogTrigger>
          <DialogContent>
            <DialogTitle>Add a customer</DialogTitle>
            <DialogDescription>Their email address tells them apart.</DialogDescription>
            <div className="generated">
              <OperationForm
                op={customersCreateCustomerOperation}
                client={sdk}
                onDone={() => {
                  setAdding(false);
                  page.reload();
                }}
              />
            </div>
          </DialogContent>
        </Dialog>
      </div>
      <div className="flex gap-3">
        <Input
          className="w-64"
          type="search"
          aria-label="Search by name"
          placeholder="Search by name"
          value={q}
          onChange={event => {
            setQ(event.target.value);
            // A cursor belongs to the search and the sort it was read with.
            setCursors([]);
          }}
        />
        <Select
          className="w-48"
          aria-label="Sort"
          value={String(sort)}
          onChange={event => {
            setSort(event.target.value as CustomersListCustomersSort);
            setCursors([]);
          }}
        >
          <option value="name">By name</option>
          <option value="-createdAt">Newest first</option>
        </Select>
      </div>
      {page.error ? <Message error={page.error} /> : null}
      {page.data?.items.length === 0 ? <Muted>No customer matches.</Muted> : null}
      {page.data && page.data.items.length > 0 ? (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Name</TableHead>
              <TableHead>Email</TableHead>
              <TableHead>Company</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {page.data.items.map(customer => (
              <TableRow key={customer.id}>
                <TableCell>{customer.name}</TableCell>
                <TableCell>{customer.email}</TableCell>
                <TableCell>{customer.company}</TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      ) : null}
      <div className="flex gap-2">
        <Button variant="outline" size="sm" disabled={cursors.length === 0} onClick={() => setCursors(cursors.slice(0, -1))}>
          Back
        </Button>
        <Button variant="outline" size="sm" disabled={!page.data?.next} onClick={() => setCursors([...cursors, page.data!.next!])}>
          Next
        </Button>
      </div>
    </div>
  );
}
