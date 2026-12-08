# @schemas/fixture-sub-api-sdk

TypeScript SDK for the fixture-sub-api API. Auto-generated from GraphQL schema.

**Do not edit manually.** Regenerate via: `superschematic build schemas/fixture-sub-api/schema.json` (from the schemas root).

## Installation

This is a workspace package. Add it from the repository that generated it:

```bash
bun add @schemas/fixture-sub-api-sdk
```

## Usage

### Basic Setup

```typescript
import { FixtureSubApiSDK } from '@schemas/fixture-sub-api-sdk';

const sdk = new FixtureSubApiSDK({
  baseUrl: 'https://api.example.com',
  auth: {
    token: 'your-jwt-token'
  }
});
```

### Authentication

The SDK supports multiple authentication strategies:

#### Static Token

```typescript
const sdk = new FixtureSubApiSDK({
  baseUrl: 'https://api.example.com',
  auth: {
    token: 'your-static-jwt-token'
  }
});
```

#### Dynamic Token (Async)

```typescript
const sdk = new FixtureSubApiSDK({
  baseUrl: 'https://api.example.com',
  auth: {
    getToken: async () => {
      return await getTokenFromStorage();
    }
  }
});
```

#### Token Refresh

The SDK can automatically refresh expired tokens:

```typescript
const sdk = new FixtureSubApiSDK({
  baseUrl: 'https://api.example.com',
  auth: {
    getToken: async () => await getTokenFromStorage(),
    refreshToken: async () => {
      // Your token refresh logic
      const response = await fetch('/auth/refresh', {
        method: 'POST',
        // ... refresh logic
      });
      const { token } = await response.json();
      return token;
    }
  }
});
```

#### Managing Tokens

```typescript
// Update token
sdk.setToken('new-jwt-token');

// Clear token
sdk.clearToken();
```

### Making API Calls

#### OrdersNamespace

```typescript
// Example: orderFeed
const result = await sdk.orders.orderFeed();
```

### Paged Lists

A paged operation (`@paginated`) returns one page, `{ items, next }`:
pass `next` back as `cursor` for the page after it, until `next` is
`null`. Its `<method>All` yields every item, asking for each page only
when the loop reaches it.

```typescript
const page = await sdk.orders.pagedOrders();
if (page.next !== null) {
  const after = await sdk.orders.pagedOrders({ cursor: page.next });
}

for await (const item of sdk.orders.pagedOrdersAll()) {
  console.log(item);
}
```

### Live Results

`live.ts` is the SDK's live client: it reads each `@subscribable` operation
through one store, so two readers of an operation with the same arguments
share one stream and one result. A reader gets a state: `loading`, a
`success` with its `data`, or an `error`. The stream opens with the first
reader and closes a short time after the last one leaves (`closeDelayMs`).
`store.ts` is the store, which knows no UI library, and `react.ts` is
React's binding: a hook per `@subscribable` operation and one per write.
Every stream is a subscription on one socket to the API, at
`/api/subscriptions`, which opens with the first and closes when
the last one ends; `new FixtureSubApiLive(sdk, { subscriptions: 'sse' })`
reads each over a stream of its own.

```tsx
import { FixtureSubApiLive } from '@schemas/fixture-sub-api-sdk/live';
import { FixtureSubApiLiveProvider } from '@schemas/fixture-sub-api-sdk/react';

const live = new FixtureSubApiLive(sdk);
root.render(<FixtureSubApiLiveProvider client={live}><App /></FixtureSubApiLiveProvider>);
```

In a component, a read's hook returns its state, and a write's hook returns
`send`, which resolves to the state the write settles in, and the state of
the last write sent.

### Error Handling

```typescript
import {
  ApiError,
  ValidationError,
  AuthenticationError,
  AuthorizationError,
  NetworkError
} from '@schemas/fixture-sub-api-sdk';

try {
  const result = await sdk.someNamespace.someMethod(input);
} catch (error) {
  if (error instanceof ValidationError) {
    // Input validation failed
    console.error('Validation errors:', error.errors);
    console.error('All messages:', error.getAllMessages());
  } else if (error instanceof AuthenticationError) {
    // Authentication required or token expired
    console.error('Auth error:', error.message);
  } else if (error instanceof AuthorizationError) {
    // Access forbidden
    console.error('Permission denied:', error.message);
  } else if (error instanceof ApiError) {
    // Other API error
    console.error('API error:', error.statusCode, error.message);
  } else if (error instanceof NetworkError) {
    // Network/connection error
    console.error('Network error:', error.message);
  }
}
```

### Request Cancellation

```typescript
// Create abort controller
const controller = sdk.createAbortController();

// Make request with cancellation support
const promise = sdk.someNamespace.someMethod(input, controller.signal);

// Cancel the request
controller.abort();

// Handle NetworkError
try {
  const result = await promise;
} catch (error) {
  if (error instanceof NetworkError) {
    console.log('Network request failed:', error.message);
  }
}
```

### Advanced Configuration

#### Request/Response Interceptors

```typescript
const sdk = new FixtureSubApiSDK({
  baseUrl: 'https://api.example.com',

  // Intercept requests before sending
  requestInterceptor: async (config) => {
    console.log('Sending request:', config.url);
    // Modify config if needed
    config.headers['X-Custom-Header'] = 'value';
    return config;
  },

  // Intercept responses before returning
  responseInterceptor: async (response) => {
    console.log('Received response:', response.status);
    // Transform response if needed
    return response;
  }
});
```

#### Debug Logging

```typescript
const sdk = new FixtureSubApiSDK({
  baseUrl: 'https://api.example.com',
  debug: true // Enable console logging
});
```

#### Custom Timeout

```typescript
const sdk = new FixtureSubApiSDK({
  baseUrl: 'https://api.example.com',
  timeout: 60000 // 60 seconds (default is 30000)
});
```

## Type Safety

All inputs and outputs are fully typed using the generated types from `@schemas/fixture-sub-api-types`:

```typescript
import type { SomeInputType, SomeOutputType } from '@schemas/fixture-sub-api-types';

const input: SomeInputType = {
  // Type-safe input
};

const result: SomeOutputType = await sdk.someNamespace.someMethod(input);
```

## Validation

Input validation happens automatically before requests are sent:

```typescript
try {
  await sdk.someNamespace.someMethod({
    email: 'invalid-email' // Will fail validation
  });
} catch (error) {
  if (error instanceof ValidationError) {
    console.log(error.getFieldError('email')); // "invalid format"
  }
}
```

## Generated Files

- `index.ts` - Main SDK export
- `client.ts` - HTTP client with authentication
- `types.ts` - SDK configuration and error types
- `namespaces/` - Namespace-specific API methods
- `store.ts` - The live client's store: a state and a shared stream per operation and arguments
- `live.ts` - The live client: a query per `@subscribable` operation
- `react.ts` - React's binding of the live client: a hook per `@subscribable` operation and per write

## Dependencies

- Native `fetch` - HTTP client (override via `config.fetch`)
- `@schemas/fixture-sub-api-types` - TypeScript types (peer dependency, generated from schema)
- `react` - React 18 or later, for `react.ts` alone (optional peer dependency)
