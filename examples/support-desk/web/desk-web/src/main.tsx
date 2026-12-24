import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { DeskApiLive } from '@desk/desk-api-sdk/live';
import { DeskApiLiveProvider } from '@desk/desk-api-sdk/react';
import { loadApis } from '../config.generated.ts';
import { App } from './app.tsx';
import { SdkProvider } from './lib/sdk.ts';
import './styles.css';

// loadApis reads where the API is from the site's own origin, so one build
// runs in every environment and no address is compiled in.
const { deskApi } = await loadApis();
// The session is a cookie that no script reads: the browser sends it.
const sdk = deskApi.client({ credentials: 'same-origin' });

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <SdkProvider value={sdk}>
      <DeskApiLiveProvider client={new DeskApiLive(sdk)}>
        <App />
      </DeskApiLiveProvider>
    </SdkProvider>
  </StrictMode>
);
