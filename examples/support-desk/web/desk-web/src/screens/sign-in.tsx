import { useState } from 'react';
import type { RegisterResult } from '@desk/desk-api-types/types';
import { identity } from '@desk/desk-api-ui';
import { SignIn, SignOut, SignUp } from '@desk/desk-api-ui/react';
import { Button } from '@/components/ui/button.tsx';

// All the site knows of signing in. With schemas/services/desk-api/src/
// account.schema.ts, it is what to change for another way to sign in: the
// rest of the site asks only GET auth/me who the caller is.

export function SignInScreen({ onSignedIn }: { onSignedIn: () => void }) {
  const [registering, setRegistering] = useState(false);
  const [waiting, setWaiting] = useState(false);
  return (
    <main className="generated mx-auto mt-24 max-w-sm px-6">
      <h1>Support desk</h1>
      {waiting ? <p role="status">Your account is made. An administrator approves it before you can sign in.</p> : null}
      {registering ? (
        <SignUp
          identity={identity}
          onDone={result => {
            // The first person is the administrator and is signed in; anyone after waits.
            const { pending } = result as RegisterResult;
            setWaiting(pending);
            setRegistering(false);
            if (!pending) onSignedIn();
          }}
        />
      ) : (
        <SignIn identity={identity} onDone={onSignedIn} />
      )}
      <Button variant="ghost" onClick={() => setRegistering(!registering)}>
        {registering ? 'I have an account' : 'Make an account'}
      </Button>
    </main>
  );
}

export function SignOutButton({ onSignOut }: { onSignOut: () => void }) {
  return <SignOut identity={identity} onDone={onSignOut} />;
}
