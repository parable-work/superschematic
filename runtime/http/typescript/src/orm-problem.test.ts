import { expect, test } from 'bun:test';
import { handlerRefusal, repositoryProblem, repositoryStatus, tenantRefusal } from './orm-problem.js';
import { HttpProblem, problemBody } from './problem.js';

test('route-specific errors preserve disclosure boundaries across ORM bundles', () => {
  const access = Object.assign(new Error('Issue private-id is forbidden'), { name: 'AccessRefusedError', needs: 'write' });
  expect(repositoryStatus(access)).toBe(403);
  const table = repositoryProblem(access, 'Issue', 'table')!;
  expect(table.cause).toBe(access);
  expect(problemBody(table, 'r').detail).toBe("Issue: the row is not one the caller's grants reach");
  expect(repositoryProblem(access, 'Issue', 'share')?.message).toBe(access.message);
  expect(handlerRefusal(access, false)).toBeUndefined();
  expect(problemBody(handlerRefusal(access, true)!, 'r')).toMatchObject({
    status: 403, detail: 'Insufficient permissions', details: { needs: 'write' },
  });
  const structured = { name: access.name, needs: 'read' };
  expect(repositoryProblem(structured, 'Issue', 'feature')).toMatchObject({ status: 403, details: { needs: 'read' } });
  expect(repositoryProblem(structured, 'Issue', 'table')).toBeUndefined();
  expect(repositoryStatus(structured)).toBeUndefined();
});

test('tenant refusals are separate from application mappings and unknown errors pass through', () => {
  const missing = Object.assign(new Error('internal'), { name: 'NoTenantError' });
  expect(tenantRefusal(missing)).toMatchObject({ status: 403, message: 'Tenant context is required' });
  expect(tenantRefusal({ name: 'NoTenantError' })).toBeUndefined();
  const conflict = new HttpProblem(409, 'busy');
  expect(repositoryProblem(conflict, 'Issue', 'table')).toBe(conflict);
  expect(repositoryProblem(new Error('unknown'), 'Issue', 'table')).toBeUndefined();
});
