import { useCallback, type ReactNode } from 'react';
import { ApiError } from '@desk/desk-api-sdk';
import { useDeskApiLive } from '@desk/desk-api-sdk/react';
import type { CurrentUser } from '@desk/desk-api-types/types';
import { adminListUsersOperation, customersListCustomersOperation, mayTake, reportsCustomerLoadOperation, ticketsListTicketsOperation } from '@desk/desk-api-ui';
import { UIProvider } from '@desk/desk-api-ui/react';
import { Message } from './components/message.tsx';
import { Link, usePath } from './lib/route.tsx';
import { useLoad, useSdk } from './lib/sdk.ts';
import { cn } from './lib/utils.ts';
import { AccountScreen, PeopleScreen } from './screens/admin.tsx';
import { CustomersScreen } from './screens/customers.tsx';
import { ReportScreen } from './screens/report.tsx';
import { SignInScreen, SignOutButton } from './screens/sign-in.tsx';
import { TicketScreen } from './screens/ticket.tsx';
import { TicketsScreen } from './screens/tickets.tsx';

export function App() {
  const sdk = useSdk();
  const live = useDeskApiLive();
  const me = useLoad(useCallback(signal => sdk.account.me(signal), [sdk]));

  let content: ReactNode = null;
  if (me.data) content = <Desk me={me.data} onSignOut={me.reload} />;
  else if (me.error instanceof ApiError && me.error.statusCode === 401) content = <SignInScreen onSignedIn={me.reload} />;
  else if (me.error) content = <Message error={me.error} />;

  // The generated components take their client, and what the caller may do,
  // from here. The choices give a form's text field a select.
  return (
    <UIProvider client={sdk} live={live} permissions={me.data?.permissions} choices={{ audience: [{ value: 'everyone', label: 'Everyone' }, { value: 'private', label: 'Only me' }] }}>
      {content}
    </UIProvider>
  );
}

// Each page with the operation it reads, whose generated model holds the
// permissions its route requires: the site writes no permission down.
const PAGES = [
  { path: '/', label: 'Tickets', reads: ticketsListTicketsOperation },
  { path: '/customers', label: 'Customers', reads: customersListCustomersOperation },
  { path: '/report', label: 'Report', reads: reportsCustomerLoadOperation },
  { path: '/people', label: 'People', reads: adminListUsersOperation }
];

function Desk({ me, onSignOut }: { me: CurrentUser; onSignOut: () => void }) {
  const path = usePath();
  return (
    <div className="mx-auto max-w-5xl px-6 py-6">
      <header className="mb-8 flex flex-wrap items-center gap-x-6 gap-y-2 border-b pb-4">
        <span className="font-semibold">Support desk</span>
        <nav className="flex flex-auto gap-4">
          {PAGES.filter(page => mayTake(page.reads, me.permissions)).map(page => (
            <Link key={page.path} href={page.path} className={cn('text-muted-foreground', path === page.path && 'text-foreground')}>
              {page.label}
            </Link>
          ))}
        </nav>
        <Link href="/account">{me.user.name}</Link>
        <SignOutButton onSignOut={onSignOut} />
      </header>
      <main>
        <Screen path={path} onSignOut={onSignOut} />
      </main>
    </div>
  );
}

function Screen({ path, onSignOut }: { path: string; onSignOut: () => void }) {
  const ticket = /^\/tickets\/([^/]+)$/.exec(path);
  if (ticket) return <TicketScreen key={ticket[1]} id={ticket[1]!} />;
  switch (path) {
    case '/':
      return <TicketsScreen />;
    case '/customers':
      return <CustomersScreen />;
    case '/report':
      return <ReportScreen />;
    case '/people':
      return <PeopleScreen />;
    case '/account':
      return <AccountScreen onSignOut={onSignOut} />;
    default:
      return <p>There is no such page.</p>;
  }
}
