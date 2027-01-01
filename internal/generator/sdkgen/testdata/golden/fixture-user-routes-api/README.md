# @schemas/fixture-user-routes-api-sdk

TypeScript SDK for the fixture-user-routes-api API. Auto-generated from GraphQL schema.

**Do not edit manually.** Regenerate via: `superschematic build schemas/fixture-user-routes-api/schema.json` (from the schemas root).

## Installation

This is a workspace package. Add it from the repository that generated it:

```bash
bun add @schemas/fixture-user-routes-api-sdk
```

## Usage

### Basic Setup

```typescript
import { FixtureUserRoutesApiSDK } from '@schemas/fixture-user-routes-api-sdk';

const sdk = new FixtureUserRoutesApiSDK({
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
const sdk = new FixtureUserRoutesApiSDK({
  baseUrl: 'https://api.example.com',
  auth: {
    token: 'your-static-jwt-token'
  }
});
```

#### Dynamic Token (Async)

```typescript
const sdk = new FixtureUserRoutesApiSDK({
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
const sdk = new FixtureUserRoutesApiSDK({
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

### Sessions

A user signs in with the user model's login (D50), and the login chooses
how the session travels. This API's login is
`sdk.account.login`.

A bearer session's login answers its token, which the client sends once it
is set (or passed as `auth.token`):

```typescript
const { token } = await sdk.account.login({ login: 'ada@example.com', password });
sdk.setToken(token!);
```

A browser app takes a cookie session: with `credentials: 'include'` the
client passes the credentials mode to `fetch`, so the browser sends and
receives the session cookie, across origins too, and a login with session
`cookie` answers no token. Without `auth`, the client sends no
`Authorization`, which the server would read before the cookie:

```typescript
import { SessionTransport } from '@schemas/fixture-user-routes-api-types';

const sdk = new FixtureUserRoutesApiSDK({
  baseUrl: 'https://api.example.com',
  credentials: 'include',
});
await sdk.account.login({ login: 'ada@example.com', password, session: SessionTransport.Cookie });
```

A cross-origin app's origin is one of the identity config's
`trustedOrigins`: the server refuses a cookie login, and every cookie
request but `GET`, `HEAD` and `OPTIONS`, from another origin, with 403
`cross_origin`. A session has no refresh: after a 401, sign in again.

### Making API Calls

#### AccountNamespace

```typescript
// Example: capabilities
const result = await sdk.account.capabilities();
```

#### AccountAdminNamespace

```typescript
// Example: approveUser
const result = await sdk.accountAdmin.approveUser();
```

#### GreetingNamespace

```typescript
// Example: greet
const result = await sdk.greeting.greet();
```

### Error Handling

```typescript
import {
  ApiError,
  ValidationError,
  AuthenticationError,
  AuthorizationError,
  NetworkError
} from '@schemas/fixture-user-routes-api-sdk';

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
const sdk = new FixtureUserRoutesApiSDK({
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
const sdk = new FixtureUserRoutesApiSDK({
  baseUrl: 'https://api.example.com',
  debug: true // Enable console logging
});
```

#### Custom Timeout

```typescript
const sdk = new FixtureUserRoutesApiSDK({
  baseUrl: 'https://api.example.com',
  timeout: 60000 // 60 seconds (default is 30000)
});
```

## Type Safety

All inputs and outputs are fully typed using the generated types from `@schemas/fixture-user-routes-api-types`:

```typescript
import type { SomeInputType, SomeOutputType } from '@schemas/fixture-user-routes-api-types';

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

## Dependencies

- Native `fetch` - HTTP client (override via `config.fetch`)
- `@schemas/fixture-user-routes-api-types` - TypeScript types (peer dependency, generated from schema)
