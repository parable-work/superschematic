# fixture-reactions-db TypeScript Types

Auto-generated TypeScript types and validation helpers for the `fixture-reactions-db` schema.

## Overview

This module provides type-safe TypeScript interfaces and utilities for working with the fixture-reactions-db schema on the client side. It includes:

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
import type { GenericInt64, GenericJSON, IdentityUUID, TemporalDateTime, Cycle, CycleChange, CycleDeadline, Issue, Project, ProjectChange, Task, TaskChange,  } from '@schemas/fixture-reactions-db-types/types';

// Or from main entry (re-exports everything, including scalar validation)
import { ValidationErrors, ValidationResult } from '@schemas/fixture-reactions-db-types';
```

### Validation

All scalar types and complex types have validation functions. Use subpath imports for smaller bundles:

```typescript
// Granular import (~1KB) - recommended for tree-shaking
import { validateEmail, validateEmailRequired } from '@schemas/fixture-reactions-db-types/validators/scalars/email';

// Or import all validators (full bundle)
import { validateEmail } from '@schemas/fixture-reactions-db-types';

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

- `types/` - Pure TypeScript types (no runtime); use `@schemas/fixture-reactions-db-types/types` for zero-runtime imports
- `validators/` - Validation functions; use `@schemas/fixture-reactions-db-types/validators/scalars/<name>` for granular imports
- `mask/` - Secret-masking helpers for types with @secret fields
- `index.ts` - Main export (re-exports all; backward compatible)

## Type System


### Scalars (4)


- **Generic.Int64** - Signed 64-bit integer; range bounded by JavaScript's safe-integer ceiling.
  - TypeScript type: `number`
  - Minimum: -9007199254740991
  - Maximum: 9007199254740991


- **Generic.JSON** - Any valid JSON value: object, array, primitive, or null
  - TypeScript type: `JSONValue`


- **Identity.UUID** - UUID v4 with automatic base62 encoding for client-facing APIs
  - TypeScript type: `string`
  - Pattern: `^([0-9A-Za-z]{1,22}|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$`


- **Temporal.DateTime** - ISO8601 datetime string. Epoch wire values keep this scalar and declare x-temporal-format (unix, unix_millis, unix_micros, unix_nanos) on the property; the unit is never guessed from digit count.
  - TypeScript type: `JSDate`
  - Wire format: TypeScript schemas use `@temporalFormat('...')`; JSON/YAML schemas use `x-temporal-format`.







### Types (8)


- **Cycle** - A cycle of a team (#818): a cycle that completes hands each of its
unfinished issues to the next cycle of its team by start, each an update
of the issue, and marks it carried over. A cycle with more than 200 such
issues hands them over 200 a command, from a deadline on the cycle that
goes on from the last issue.

- **CycleChange** - The writes of Cycle's rows its behaviors hear, one message per write, whoever makes it, which a trigger of the table writes and a behavior worker runs (D103).

- **CycleDeadline** - The deadlines Cycle's behaviors arm, one message per row, use and deadline, due when it falls due (D103).

- **Issue** - An issue in a cycle, or in none (#818). One that is done or dropped has
an outcome, and stays in its cycle when the cycle completes.

- **Project** - A project (D103): its status is a Workflow, which its tasks move. It is
done once every task is done with success, and failed once one fails. The
rules hear Task's writes through task.project, whoever makes them. Its
headline is the title of the task that last started, which that task's
rule sets (#818), and the set stamps its updatedAt, as a repository's
update would.

- **ProjectChange** - The writes of Project's rows its behaviors hear, one message per write, whoever makes it, which a trigger of the table writes and a behavior worker runs (D103).

- **Task** - A task of a project (D103): a task that starts moves its project to
active, and one marked urgent starts. A task that starts gives its
project its title as the headline, an update of the project, and one
that is done clears its own priority, an update of itself (#818).

- **TaskChange** - The writes of Task's rows its behaviors hear, one message per write, whoever makes it, which a trigger of the table writes and a behavior worker runs (D103).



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

Run from project root. Output: `types/typescript/fixture-reactions-db/` under the configured output root.

## Notes

- This is an auto-generated module. **DO NOT EDIT** these files manually.
- All validation is client-side only and should be considered a convenience feature.
- Server-side validation is always authoritative.
