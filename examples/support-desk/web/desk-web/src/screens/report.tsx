import { useCallback, useState } from 'react';
import { Message, Muted } from '@/components/message.tsx';
import { Select } from '@/components/ui/input.tsx';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table.tsx';
import { useLoad, useSdk } from '@/lib/sdk.ts';

export function ReportScreen() {
  const sdk = useSdk();
  const [days, setDays] = useState(30);
  const report = useLoad(useCallback(signal => sdk.reports.customerLoad({ days }, signal), [sdk, days]));
  return (
    <div className="flex flex-col gap-6">
      <div className="flex items-center justify-between">
        <h1>Customer load</h1>
        <Select className="w-40" aria-label="Period" value={days} onChange={event => setDays(Number(event.target.value))}>
          <option value={7}>Last 7 days</option>
          <option value={30}>Last 30 days</option>
          <option value={365}>Last year</option>
        </Select>
      </div>
      {report.error ? <Message error={report.error} /> : null}
      {report.data?.length === 0 ? <Muted>No ticket was opened.</Muted> : null}
      {report.data && report.data.length > 0 ? (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Customer</TableHead>
              <TableHead>Tickets</TableHead>
              <TableHead>Unsolved</TableHead>
              <TableHead>Comments</TableHead>
              <TableHead>Oldest unsolved</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {report.data.map(row => (
              <TableRow key={row.customerId}>
                <TableCell>{row.customerName}</TableCell>
                <TableCell>{row.tickets}</TableCell>
                <TableCell>{row.unsolved}</TableCell>
                <TableCell>{row.comments}</TableCell>
                <TableCell>{row.oldestUnsolvedAt?.toLocaleDateString()}</TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      ) : null}
    </div>
  );
}
