import type { ReactNode } from 'react';
import { ApiError, ValidationError } from '@desk/desk-api-sdk';

/** What went wrong with a call, in the server's words. */
export function Message({ error }: { error: Error }) {
  return (
    <p role="alert" className="text-destructive">
      {messageOf(error)}
    </p>
  );
}

function messageOf(error: Error): string {
  // The SDK checks an input before it sends it, and names each field.
  if (error instanceof ValidationError) return error.getAllMessages().join(' ');
  // A Workflow that refuses a move gives the reason alone in details, beside
  // a message that is written for a log.
  const reason: unknown = error instanceof ApiError ? error.response?.details?.reason : undefined;
  return typeof reason === 'string' ? reason : error.message;
}

export function Muted({ children }: { children: ReactNode }) {
  return <p className="text-muted-foreground">{children}</p>;
}
