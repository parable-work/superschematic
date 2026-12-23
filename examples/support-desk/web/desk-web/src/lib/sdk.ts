import { createContext, useCallback, useContext, useEffect, useState } from 'react';
import type { DeskApiSDK } from '@desk/desk-api-sdk';

const SdkContext = createContext<DeskApiSDK | null>(null);

export const SdkProvider = SdkContext.Provider;

/** The API's generated client. Every call the site makes goes through it. */
export function useSdk(): DeskApiSDK {
  const sdk = useContext(SdkContext);
  if (!sdk) throw new Error('useSdk: no SdkProvider above this component');
  return sdk;
}

export type Loaded<T> = { data?: T; error?: Error; loading: boolean; reload: () => void };

/**
 * Reads something once, and again when read changes (wrap it in useCallback)
 * or reload is called. The last answer stays while the next one loads.
 */
export function useLoad<T>(read: (signal: AbortSignal) => Promise<T>): Loaded<T> {
  const [state, setState] = useState<{ data?: T; error?: Error; loading: boolean }>({ loading: true });
  const [turn, setTurn] = useState(0);
  useEffect(() => {
    const abort = new AbortController();
    setState(last => ({ ...last, loading: true }));
    read(abort.signal).then(
      data => abort.signal.aborted || setState({ data, loading: false }),
      (error: Error) => abort.signal.aborted || setState({ error, loading: false })
    );
    return () => abort.abort();
  }, [read, turn]);
  return { ...state, reload: useCallback(() => setTurn(n => n + 1), []) };
}

/** Every item of a list the site shows whole, from the SDK's ...All iterator, which reads page after page. */
export async function collect<T>(items: AsyncIterable<T>): Promise<T[]> {
  const all: T[] = [];
  for await (const item of items) all.push(item);
  return all;
}
