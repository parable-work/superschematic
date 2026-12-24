import { useSyncExternalStore, type ComponentProps } from 'react';
import { cn } from './utils';

// The desk has six addresses, so this is its router. A larger site takes a
// library here; desk-web's fallback already serves index.html for any path.

function subscribe(listener: () => void): () => void {
  window.addEventListener('popstate', listener);
  return () => window.removeEventListener('popstate', listener);
}

export function usePath(): string {
  return useSyncExternalStore(subscribe, () => window.location.pathname);
}

export function navigate(path: string): void {
  window.history.pushState(null, '', path);
  window.dispatchEvent(new PopStateEvent('popstate'));
}

export function Link({ href, className, ...props }: ComponentProps<'a'> & { href: string }) {
  return (
    <a
      href={href}
      className={cn('text-primary font-medium hover:underline', className)}
      onClick={event => {
        if (event.metaKey || event.ctrlKey || event.shiftKey) return;
        event.preventDefault();
        navigate(href);
      }}
      {...props}
    />
  );
}
