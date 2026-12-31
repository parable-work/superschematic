# fixture-ordered-db TypeScript Types

Auto-generated TypeScript types and validation helpers for the `fixture-ordered-db` schema.

## Overview

This module provides type-safe TypeScript interfaces and utilities for working with the fixture-ordered-db schema on the client side. It includes:

- **Type definitions** - TypeScript interfaces for all types, scalars, enums, and unions
- **Validation** - Client-side validation matching server-side constraints

## Installation

```bash
bun install
bun run build
```

## Usage

### Importing Types

```typescript
// Type-only import (zero runtime) - use for smallest bundle
import type { GenericInt64, IdentityUUID, Row, RowRankEnds, Sheet, Task, TaskRankEnds, View, ViewRankEnds,  } from '@schemas/fixture-ordered-db-types/types';

// Or from main entry (re-exports everything, including scalar validation)
import { ValidationErrors, ValidationResult } from '@schemas/fixture-ordered-db-types';
```

### Validation

All scalar types and complex types have validation functions. Use subpath imports for smaller bundles:

```typescript
// Granular import (~1KB) - recommended for tree-shaking
import { validateEmail, validateEmailRequired } from '@schemas/fixture-ordered-db-types/validators/scalars/email';

// Or import all validators (full bundle)
import { validateEmail } from '@schemas/fixture-ordered-db-types';

// Optional validation
const [valid, errors1] = validateEmail("user@example.com");

// Required validation
const [valid2, errors2] = validateEmailRequired(null);
```

### Validation Error Format

Validation errors follow a standardized format (see `validation_errors.md`):

```typescript
{
  "fieldName": [
    { "validator": "maxLength", "message": "must be less than 255 characters" }
  ],
  "fieldName2": [
    { "validator": "required", "message": "required field" }
  ],
  "nestedField": {
    "nestedFieldName": [
      { "validator": "pattern", "message": "invalid format" }
    ]
  }
}
```

## Generated Files

- `types/` - Pure TypeScript types (no runtime); use `@schemas/fixture-ordered-db-types/types` for zero-runtime imports
- `validators/` - Validation functions; use `@schemas/fixture-ordered-db-types/validators/scalars/<name>` for granular imports
- `mask/` - Secret-masking helpers for types with @secret fields
- `index.ts` - Main export (re-exports all; backward compatible)

## Type System


### Scalars (2)


- **Generic.Int64** - Signed 64-bit integer; range bounded by JavaScript's safe-integer ceiling.
  - TypeScript type: `number`
  - Minimum: -9007199254740991
  - Maximum: 9007199254740991


- **Identity.UUID** - UUID v4 with automatic base62 encoding for client-facing APIs
  - TypeScript type: `string`
  - Pattern: `^([0-9A-Za-z]{1,22}|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$`







### Types (7)


- **Row** - A row of a sheet, in the order a person sets (#1316): each sheet's rows
are ordered among themselves on rank, an order key with a key between
any two, so a move writes the one row. A create puts its row at the end
of its sheet, and a row that changes sheet goes to the end of the one it
joins.

- **RowRankEnds** - On a table, one row per group, kept for the table as a whole: the lowest and the highest position the group has given, which a delete leaves where they were, and how many placements it has made. Every placement writes it held to the version it read, so two at once never take one position.

- **Sheet** - A sheet of rows a person arranges.

- **Task** - A task in a lane a person names, or in none yet: each lane's tasks are
ordered among themselves, and so are the tasks of no lane, a group of
their own that reads after every lane's.

- **TaskRankEnds** - On a table, one row per group, kept for the table as a whole: the lowest and the highest position the group has given, which a delete leaves where they were, and how many placements it has made. Every placement writes it held to the version it read, so two at once never take one position.

- **View** - A view of the workspace, all of them in one order. The behaviors' code
makes its key, a version 7 UUID.

- **ViewRankEnds** - On a table, one row per group, kept for the table as a whole: the lowest and the highest position the group has given, which a delete leaves where they were, and how many placements it has made. Every placement writes it held to the version it read, so two at once never take one position.



## Development

### Building

```bash
bun run build
```

### Watching for Changes

```bash
bun run watch
```

### Cleaning

```bash
bun run clean
```

## Regeneration

```bash
superschematic build <service-dir>
```

Run from project root. Output: `types/typescript/fixture-ordered-db/` under the configured output root.

## Notes

- This is an auto-generated module. **DO NOT EDIT** these files manually.
- All validation is client-side only and should be considered a convenience feature.
- Server-side validation is always authoritative.
