import { useState } from 'react';
import { identity, type IdentityRoleValue, type IdentityUserValue } from '@desk/desk-api-ui';
import { Account, NewUser, RoleForm, Roles, UserDetail, Users } from '@desk/desk-api-ui/react';
import { Button } from '@/components/ui/button.tsx';
import { Dialog, DialogContent, DialogDescription, DialogTitle } from '@/components/ui/dialog.tsx';

// The generated pages (outputs.sdk.typescript.ui in desk-api's config),
// mounted as they are. styles.css gives .generated the desk's look. Each
// shows an action only to a caller who may take it.

type Open = { kind: 'user'; user: IdentityUserValue } | { kind: 'newUser' } | { kind: 'role'; role?: IdentityRoleValue };

export function PeopleScreen() {
  const [open, setOpen] = useState<Open>();
  // A changed key mounts the lists again, which reads them again.
  const [turn, setTurn] = useState(0);
  const close = () => {
    setOpen(undefined);
    setTurn(turn + 1);
  };
  return (
    <div className="generated" key={turn}>
      <Users identity={identity} onSelect={user => setOpen({ kind: 'user', user })} onCreate={() => setOpen({ kind: 'newUser' })} />
      <Roles identity={identity} onSelect={role => setOpen({ kind: 'role', role })} onCreate={() => setOpen({ kind: 'role' })} />
      <Dialog open={open !== undefined} onOpenChange={shown => shown || close()}>
        <DialogContent className="generated">
          <DialogTitle className="sr-only">{open?.kind === 'role' ? 'Role' : 'Person'}</DialogTitle>
          <DialogDescription className="sr-only">What an administrator may change.</DialogDescription>
          {open?.kind === 'user' ? <UserDetail identity={identity} user={open.user} /> : null}
          {open?.kind === 'newUser' ? <NewUser identity={identity} onDone={close} /> : null}
          {open?.kind === 'role' ? <RoleForm identity={identity} role={open.role} onDone={close} onDelete={close} /> : null}
          <Button variant="outline" onClick={close}>
            Close
          </Button>
        </DialogContent>
      </Dialog>
    </div>
  );
}

export function AccountScreen({ onSignOut }: { onSignOut: () => void }) {
  return (
    <div className="generated">
      <Account identity={identity} onSignOut={onSignOut} />
    </div>
  );
}
